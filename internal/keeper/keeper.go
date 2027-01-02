// Package keeper keeps verified and published task branches mergeable (KP4-KP7). One Pass
// syncs with the remote, rebases only the branches that would conflict with their base
// (reusing recorded resolutions with rerere and asking the resolver agent for the rest),
// fixes branches whose gate turned red after a restack, re-publishes published tasks that
// changed and publishes approved tasks whose dependencies now allow it.
//
// It takes no run lock: it claims each task (store.ClaimTasks) before changing it or running
// the pipeline on it, and leaves busy tasks alone, reporting them in Result.Busy.
package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/mergewatch"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/prcomments"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/restack"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/syncer"
	"github.com/msidorkevich/mill/internal/sysload"
)

// How a rebase's conflicts were resolved (the resolved_by of a task-restacked event).
const (
	ResolvedByRerere = "rerere" // every conflict had a recorded resolution
	ResolvedByAgent  = "agent"  // the resolver agent resolved at least one stop
	ResolvedByNone   = "none"   // the commits replayed without conflicts
)

// Options configure one pass.
type Options struct {
	Store *store.Store
	Cfg   config.Config
	// Config returns the current configuration; the load wait (gate_max_load,
	// gate_load_wait) reads it each time a wait starts or re-polls, so a change to
	// .mill/config.toml during a pass applies to the next poll. Nil means Cfg.
	Config   func() config.Config
	Paths    project.Paths
	Host     host.Host // runs the gate; nil means host.NewExec()
	Pipeline *pipeline.Pipeline
	Goal     string    // only this goal's tasks; empty means every goal
	Tasks    []string  // only these tasks (full ids); empty means every ready task
	Out      io.Writer // one progress line per action; nil discards
	Stderr   io.Writer // status hook failures; nil discards
	// Now is the clock the CI status query and the age check of a stale index.lock run on;
	// nil means time.Now.
	Now   func() time.Time
	Force bool // run the combined check even when nothing changed since the last one
	// Claimer claims each task before the pass changes it; the zero value means
	// store.NewClaimer("keep"). The role is only the label its claim activities start with;
	// liveness follows this process's mill subcommand (e.g. "run" inside `mill run`).
	Claimer store.Claimer
	// MaxParallelGates bounds the gates re-run after restacks at the same time (and across
	// every mill process); zero means Cfg.MaxParallelGates.
	MaxParallelGates int
	// GateSlotPoll is how often a gate waiting for a slot checks again; zero means
	// publish.DefaultGateSlotPoll.
	GateSlotPoll time.Duration
	// LoadProbe reads the machine load the combined check waits on (gate_max_load,
	// gate_load_wait) and records in its log; nil means sysload.System().
	LoadProbe sysload.Probe
	// LoadPoll is how often a combined check waiting for the load to drop reads it again; zero
	// means pipeline.DefaultLoadPoll.
	LoadPoll time.Duration
	// MergeRecheckInterval is how long the base fetched for the check whether a task merged
	// meanwhile (before its fixer, resolver or re-publish) stays fresh; zero means
	// DefaultMergeRecheckInterval, a negative value fetches before every check.
	MergeRecheckInterval time.Duration
	// Fetch fetches remote in dir for that check; nil means gitx.Fetch.
	Fetch func(ctx context.Context, dir, remote string) error
	// Sleep waits between the attempts of a failed fetch; nil means gitx.SleepContext.
	Sleep func(ctx context.Context, d time.Duration) error
	// TryAgent, when set, is asked for an agent slot before the gate fixer or the conflict
	// resolver starts on taskID (Pass hands it to the sync's resolver too). ok false starts no
	// agent and leaves the task as it was (no claim held, status and branch unchanged) and lists
	// it in Result.Skipped; the next pass tries again.
	// With ok true, release is called once the fixer has finished, on success or failure. nil
	// starts the fixers without asking (agents unlimited by the pass).
	TryAgent func(taskID string) (release func(), ok bool)
	// Step, when set, is told the slow step a pass is in and what it waits on: it is called
	// when a step starts (waitsOn empty), each time what it waits on changes (a load above
	// gate_max_load, the gate slot, the CI probes), when the step ends, and with ("", "")
	// when the pass ends, also on error. Nil reports nothing.
	Step func(step, waitsOn string)
	// QueueWork, when set, makes a pass queue the CI fixer of a task (its CI failure, or its
	// gate red after the sync's restack) as store.CommandCIFix work instead of running it;
	// RunWork runs it later. It also makes a pass queue the local gate of a restacked task
	// (restack_gate = "local", or the sync's re-gate) as a gate command (gatecmd.Queue,
	// priority 1) on its head: the moved branch is recorded, and a later pass acts on the ended
	// command (it re-publishes when done, records the gate failure and queues the ci-fix fixer
	// when failed, queues the gate again when skipped). False runs the fixer and the gate
	// inline, in the pass (gatecmd.RunSpec).
	QueueWork bool
	// Hold, when set, is asked by Combined before it starts and before each probe whether the
	// host is held (remote unreachable, dark wake). When held, the check does not start, or
	// stops before the next probe, and says why; no fetch is made while held. Nil means never
	// held.
	Hold func() (reason string, held bool)
	// steps is what the pass reports its steps through; Pass and Combined set it.
	steps *stepper
}

// noAgentSlot is why a pass skipped a task whose fixer had no agent slot.
const noAgentSlot = "no agent slot free (max_parallel); tried again at the next pass"

// DefaultMergeRecheckInterval is how often, at most, a pass fetches the base again to check
// whether a task merged before acting on it. The fetch of the pass's sync counts.
const DefaultMergeRecheckInterval = time.Minute

// Rebased is a task whose own commits were replayed onto its moved base.
type Rebased struct {
	TaskID     string `json:"task_id"`
	Onto       string `json:"onto"`
	OntoSHA    string `json:"onto_sha"`
	OldHead    string `json:"old_head"`
	NewHead    string `json:"new_head"`
	ResolvedBy string `json:"resolved_by"`
}

// Blocked is a task the pass could not rebase, fix or re-publish.
type Blocked struct {
	TaskID string `json:"task_id"`
	Reason string `json:"reason"`
}

// Skipped is a task the pass did not look at, and why.
type Skipped struct {
	TaskID string `json:"task_id"`
	Reason string `json:"reason"`
}

// Result is what one pass did.
type Result struct {
	Sync           syncer.Result `json:"sync"`
	Rebased        []Rebased     `json:"rebased"`
	ResolvedRerere []string      `json:"resolved_rerere"`
	ResolvedAgent  []string      `json:"resolved_agent"`
	Fixed          []string      `json:"fixed"`
	// NeedsApproval lists approved tasks whose fixer changed files: their approval was cleared.
	NeedsApproval []string             `json:"needs_approval"`
	Blocked       []Blocked            `json:"blocked"`
	Republished   []syncer.Republished `json:"republished"`
	// NeedsRepublish lists changed published tasks whose re-publish waits for their parent.
	NeedsRepublish []syncer.NeedsRepublish `json:"needs_republish"`
	Skipped        []Skipped               `json:"skipped"`
	// Queue is what the pass did with approved tasks waiting to be published.
	Queue Queue `json:"queue"`
	// Busy lists tasks the pass left unchanged because they are being worked on (tasks the
	// sync step left alone are in Sync.Busy).
	Busy []syncer.Busy `json:"busy"`
	// CI lists the CI status changes the status hook reported at the end of the pass.
	CI []cistatus.Change `json:"ci"`
	// HookRetries lists the failed publish hooks the pass ran again, once each.
	HookRetries []HookRetry `json:"hook_retries"`
	// NoCI lists the published tasks with no CI run since their push, past ci_start_grace.
	// They are not CI pending. It is not part of the JSON document.
	NoCI []NoCIRun `json:"-"`
	// StaleHooks lists the stale events sent for the children of landed tasks. It is not part
	// of the JSON document.
	StaleHooks []StaleHook `json:"-"`
	// ReadyHooks lists the ready events sent for green tasks whose PR targets the base. It is
	// not part of the JSON document.
	ReadyHooks []ReadyHook `json:"-"`
	// CIReruns lists the tasks whose failed CI runs again because the pass re-published them.
	// It is for the record of a watch, not part of the JSON document.
	CIReruns []string `json:"-"`
	// Queued lists the keeper work the pass queued (QueueWork) instead of running it. It is
	// not part of the JSON document.
	Queued []QueuedWork `json:"-"`
	// Waiting lists the fan-in tasks whose restack conflicted while a parent had not moved onto
	// its own new base yet: they are left unchanged and unblocked, and the next pass retries
	// them. It is not part of the JSON document.
	Waiting []syncer.Waiting `json:"-"`
	// BaseWatchError is the error of the base CI watch, with what to do next; empty when the
	// watch read the base head or has no status hook. It is not part of the JSON document.
	BaseWatchError string `json:"-"`
}

// newResult is an empty Result whose lists are empty, not nil.
func newResult() Result {
	return Result{Rebased: []Rebased{}, ResolvedRerere: []string{}, ResolvedAgent: []string{}, Fixed: []string{}, NeedsApproval: []string{},
		Blocked: []Blocked{}, Republished: []syncer.Republished{}, NeedsRepublish: []syncer.NeedsRepublish{}, Skipped: []Skipped{},
		Queue: Queue{Published: []QueuePublished{}, Waiting: []QueueWaiting{}}, Busy: []syncer.Busy{}, CI: []cistatus.Change{},
		HookRetries: []HookRetry{}, Waiting: []syncer.Waiting{}}
}

type keeper struct {
	Options
	upstream string // <remote>/<base_branch>
	res      *Result
	step     *syncer.Step[*Result] // the task being restacked in a pipelined goal; nil runs inline
	recheck  *mergeRecheck         // shared by every keeper of the pass
	// fanInBad are the fan-in tasks keepGoingFanIn reported; shared by every keeper of the pass.
	fanInBad   map[string]bool
	pollFailed []string // the tasks the pass's CI status query failed for (reported)
	// ciOnly is set by CIPass: readyForReview leaves a green task whose published tree differs
	// from its head to the next Pass instead of re-publishing it.
	ciOnly bool
}

// mergeRecheck is when the pass last fetched the base.
type mergeRecheck struct {
	mu   sync.Mutex
	last time.Time
}

// fetchBase fetches the remote unless the pass fetched it less than MergeRecheckInterval ago.
// A failed fetch is an error: the task is not taken for unmerged.
func (k *keeper) fetchBase(ctx context.Context, id, action string) error {
	interval := k.MergeRecheckInterval
	if interval == 0 {
		interval = DefaultMergeRecheckInterval
	}
	if k.recheck == nil { // a keeper outside a pass has not fetched yet
		k.recheck = &mergeRecheck{}
	}
	k.recheck.mu.Lock()
	defer k.recheck.mu.Unlock()
	now := k.now()
	if interval > 0 && !k.recheck.last.IsZero() && now.Sub(k.recheck.last) < interval {
		return nil
	}
	if err := gitx.FetchRetry(ctx, k.Fetch, k.Sleep, k.Paths.Root, k.Cfg.Remote); err != nil {
		return fmt.Errorf("check whether %s merged before %s: %w", id, action, err)
	}
	k.recheck.last = now
	return nil
}

// landedMeanwhile checks, before action on task id, whether the task merged since the pass's
// sync, and records it as landed if so (in Result.Sync.Landed); the caller then skips the
// action. It must be called without holding the task's claim.
func (k *keeper) landedMeanwhile(ctx context.Context, id, action string) (bool, error) {
	if err := k.fetchBase(ctx, id, action); err != nil {
		return false, err
	}
	var missing *gitx.MissingRemoteBranchError
	if err := gitx.CheckRemoteTrackingBranch(ctx, k.Paths.Root, k.Cfg.Remote, k.Cfg.BaseBranch); errors.As(err, &missing) {
		return false, fmt.Errorf("check whether %s merged before %s: %w", id, action, err)
	}
	landed, method, err := syncer.LandIfMerged(ctx, syncer.Options{Store: k.Store, Cfg: k.Cfg, Paths: k.Paths, Host: k.Host, Out: k.Out,
		Stderr: k.Stderr, Now: k.Now, Claimer: k.Claimer}, id)
	if err != nil {
		// The base may have vanished under the check: report that one reason, not git's text.
		if cerr := gitx.CheckRemoteTrackingBranch(ctx, k.Paths.Root, k.Cfg.Remote, k.Cfg.BaseBranch); errors.As(cerr, &missing) {
			return false, fmt.Errorf("check whether %s merged before %s: %w", id, action, cerr)
		}
		return false, fmt.Errorf("check whether %s merged before %s: %w", id, action, err)
	}
	if !landed {
		return false, nil
	}
	_, err = k.recordLanded(ctx, id, method)
	return true, err
}

// mergedDuringFix checks, once the fixer ended on task id, whether its published commit merged
// while the fixer ran, and lands the task if so (in Result.Sync.Landed); the caller then
// neither re-publishes it nor runs its update hook. The fixer took time, so the base is fetched
// again whatever MergeRecheckInterval says. The caller holds the task's claim.
func (k *keeper) mergedDuringFix(ctx context.Context, id string) (bool, error) {
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return false, fmt.Errorf("%s: load its branch to check whether it merged while the fixer ran: %w", id, err)
	}
	if br.PublishedSHA == "" {
		return false, nil
	}
	if k.recheck != nil {
		k.recheck.mu.Lock()
		k.recheck.last = time.Time{}
		k.recheck.mu.Unlock()
	}
	return k.landedMeanwhile(ctx, id, "re-publishing it after the fixer")
}

// recordLanded adds task id, which landed by method, to Result.Sync.Landed with the commit
// its task-landed event names, and returns that entry.
func (k *keeper) recordLanded(ctx context.Context, id, method string) (syncer.Landed, error) {
	l := syncer.Landed{TaskID: id, Method: method}
	if method == syncer.MethodTrailer {
		l.Note = syncer.TrailerNote(id)
	}
	evs, err := k.Store.TaskEvents(ctx, id)
	if err != nil {
		return l, fmt.Errorf("%s landed; read its events to report the commit: %w", id, err)
	}
	for _, e := range evs {
		var d struct {
			Commit string `json:"commit"`
		}
		if e.Kind == "task-landed" && json.Unmarshal(e.Data, &d) == nil {
			l.Commit = d.Commit
		}
	}
	k.res.Sync.Landed = append(k.res.Sync.Landed, l)
	return l, nil
}

// landSkipped lands the skipped tasks that merged on the remote: the pass skipped them
// because they merged since its snapshot. It does not fetch: the re-check that skipped them did.
func (k *keeper) landSkipped(ctx context.Context) error {
	seen := map[string]bool{}
	for _, sk := range k.res.Skipped {
		if seen[sk.TaskID] {
			continue
		}
		seen[sk.TaskID] = true
		landed, method, err := syncer.LandIfMerged(ctx, syncer.Options{Store: k.Store, Cfg: k.Cfg, Paths: k.Paths, Host: k.Host, Out: k.Out,
			Stderr: k.Stderr, Now: k.Now, Claimer: k.Claimer}, sk.TaskID)
		if err != nil {
			return fmt.Errorf("check whether the skipped task %s merged: %w", sk.TaskID, err)
		}
		if landed {
			if _, err := k.recordLanded(ctx, sk.TaskID, method); err != nil {
				return err
			}
		}
	}
	return nil
}

// watchMerges lands every published task in the pass's scope whose review merged since the
// sync (mergewatch.Check), so that the hook retries that follow skip it: a failing retry never
// stands in for merge detection.
func (k *keeper) watchMerges(ctx context.Context) error {
	mr, err := mergewatch.Check(ctx, mergewatch.Options{Store: k.Store, Cfg: k.Cfg, Paths: k.Paths, Goal: k.Goal,
		Claimer: k.Claimer, Now: k.Now})
	for _, l := range mr.Landed {
		rl, lerr := k.recordLanded(ctx, l.TaskID, l.Method)
		if lerr != nil {
			return lerr
		}
		k.claims().Logf("%s: landed in %s (%s)", l.TaskID, strx.Short(rl.Commit), l.Method)
	}
	if err != nil {
		return fmt.Errorf("check for merged reviews before retrying failed publish hooks: %w", err)
	}
	return nil
}

// claims are the helpers shared with sync, reporting into the pass's current result.
func (k *keeper) claims() *claimwork.Worker {
	so := syncer.Options{Store: k.Store, Cfg: k.Cfg, Paths: k.Paths, Host: k.Host, Out: k.Out,
		Stderr: k.Stderr, Now: k.Now, Claimer: k.Claimer}
	w := &claimwork.Worker{Store: k.Store, Claimer: k.Claimer, Out: k.Out,
		Cfg: k.Cfg, Paths: k.Paths, Host: k.Host, MaxParallelGates: k.MaxParallelGates, GateSlotPoll: k.GateSlotPoll,
		LandParent:    syncer.LandParent(so),
		DetectLanding: syncer.DetectLanding(so),
		Who:           "keeper", Verb: "rebased",
		OnBusy: func(id, doing string) {
			k.res.Busy = append(k.res.Busy, syncer.Busy{TaskID: id, Doing: doing})
		},
		OnBlocked: func(id, reason string) {
			k.res.Blocked = append(k.res.Blocked, Blocked{TaskID: id, Reason: reason})
		},
	}
	if k.step != nil { // a nil *syncer.Step must stay a nil Background
		w.Step = k.step
	}
	return w
}

// add appends the lists a goal's restacks fill of o to r.
func (r *Result) add(o *Result) {
	r.Sync.Landed = append(r.Sync.Landed, o.Sync.Landed...)
	r.Rebased = append(r.Rebased, o.Rebased...)
	r.ResolvedRerere = append(r.ResolvedRerere, o.ResolvedRerere...)
	r.ResolvedAgent = append(r.ResolvedAgent, o.ResolvedAgent...)
	r.Fixed = append(r.Fixed, o.Fixed...)
	r.NeedsApproval = append(r.NeedsApproval, o.NeedsApproval...)
	r.Blocked = append(r.Blocked, o.Blocked...)
	r.Republished = append(r.Republished, o.Republished...)
	r.NeedsRepublish = append(r.NeedsRepublish, o.NeedsRepublish...)
	r.Skipped = append(r.Skipped, o.Skipped...)
	r.Busy = append(r.Busy, o.Busy...)
	r.Queued = append(r.Queued, o.Queued...)
	r.Waiting = append(r.Waiting, o.Waiting...)
}

// gateOptions are the publish options for re-running the gate of the claimed task id: its
// claim reads "<command>: waiting for gate" while the gate waits for a slot and
// "<command>: gate" once it holds one. *actErr is set when the claim could not be updated;
// the pass stops with it.
func (k *keeper) gateOptions(ctx context.Context, id string) (po publish.Options, actErr *error) {
	po = k.claims().PublishOptions(id)
	actErr = new(error)
	po.GateActivity = func(step string) error {
		*actErr = k.claims().Activity(ctx, id, step)
		return *actErr
	}
	return po, actErr
}

// staleIndexLockAge is how old an index.lock in a task worktree must be before a restack
// removes it as left behind by a crashed git; a younger one may belong to a running git.
const staleIndexLockAge = time.Minute

func (k *keeper) now() time.Time {
	if k.Now != nil {
		return k.Now()
	}
	return time.Now()
}

// lockTask holds the worktree of task id (claimwork.LockWorktree) while body, the fixer,
// commits there. A task without a branch or worktree is not locked: the pipeline creates or
// restores it.
func (k *keeper) lockTask(ctx context.Context, id string, body func(ctx context.Context) error) error {
	br, err := k.Store.GetBranch(ctx, id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && br.Worktree == "") {
		return body(ctx)
	}
	if err != nil {
		return fmt.Errorf("%s: load its branch to lock its worktree: %w", id, err)
	}
	return claimwork.LockWorktree(ctx, br.Worktree, br.Name, body)
}

// lockRestack records the restack of the claimed task t on its claim, then holds its worktree
// while body restacks (claimwork.LockWorktree). The gate runs once body has returned.
func (k *keeper) lockRestack(ctx context.Context, t store.Task, br store.Branch, body func(ctx context.Context) error) error {
	if err := k.claims().Activity(ctx, t.ID, "restack"); err != nil {
		return err
	}
	return claimwork.LockWorktree(ctx, br.Worktree, br.Name, body)
}

// clearStaleIndexLock removes an index.lock that a crashed git left in the worktree wt of task
// id, older than staleIndexLockAge, and says so in the output. ctx must hold wt's lock.
func (k *keeper) clearStaleIndexLock(ctx context.Context, id, wt string) error {
	_, err := gitx.ClearStaleIndexLock(ctx, wt, staleIndexLockAge, k.now, func(format string, a ...any) {
		k.claims().Logf("%s: %s", id, fmt.Sprintf(format, a...))
	})
	return err
}

// Pass runs one reconcile pass (through syncer.Sync, with the keeper's executor), then the
// fixer for red gates the sync reported, the approval queue, merge watching, hook retries, the
// CI status query and the send-back of failed CI (ci_fix), and last records the waits that
// nothing will end. Problems with one task block that
// task and are reported in the result; an error means the pass itself could not continue.
func Pass(ctx context.Context, o Options) (Result, error) {
	steps := &stepper{fn: o.Step}
	defer steps.finish()
	o.steps = steps
	res := newResult()
	if o.Claimer.Owner == "" {
		o.Claimer = store.NewClaimer("keep")
	}
	if o.Pipeline == nil {
		return res, errors.New("keeper: no pipeline to run the resolver, verifier and fixer with")
	}
	// The sync fetches first: the merge re-checks count that fetch.
	recheck := &mergeRecheck{}
	if o.Now != nil {
		recheck.last = o.Now()
	} else {
		recheck.last = time.Now()
	}
	k := &keeper{Options: o, upstream: o.Cfg.Remote + "/" + o.Cfg.BaseBranch, res: &res, recheck: recheck, fanInBad: map[string]bool{}}
	// One reconcile pass decides what to land, restack, gate, re-publish and block; the
	// keeper's executor restacks with the resolver and the fixer, the sync's does the rest.
	var kx *executor
	syncGates := &syncQueuedGates{}
	sr, err := syncer.Sync(ctx, syncer.Options{Store: o.Store, Cfg: o.Cfg, Paths: o.Paths, Host: o.Host, Out: o.Out, Stderr: o.Stderr, Now: o.Now, SkipCIStatus: true,
		ReportRedGate: true, LeaveFanIn: true, Claimer: o.Claimer, MaxParallelGates: o.MaxParallelGates, GateSlotPoll: o.GateSlotPoll,
		Pipeline: o.Pipeline, ResolveOrigin: store.OriginKeepResolve, Fetch: o.Fetch, Sleep: o.Sleep, MergeRecheckInterval: o.MergeRecheckInterval,
		TryAgent: o.TryAgent, QueueGate: k.unlessParentPending(k.syncQueueGate(syncGates)),
		Executor: func(sx *syncer.Executor, d reconcile.Deps) syncer.PassExecutor {
			kx = newExecutor(k, sx, d)
			return kx
		}})
	if kx != nil {
		kx.close()
	}
	// The restacks recorded the tasks they found merged meanwhile (e.g. while the fixer ran).
	landedInRestacks := res.Sync.Landed
	res.Sync = sr
	res.Sync.Landed = append(res.Sync.Landed, landedInRestacks...)
	res.Queued = append(res.Queued, syncGates.queued...)
	if err != nil {
		return res, err
	}
	// The sync logged the tasks its pass skipped.
	for _, sk := range sr.Skipped {
		res.Skipped = append(res.Skipped, Skipped{TaskID: sk.TaskID, Reason: sk.Reason})
	}
	// A task skipped because it merged since the snapshot is landed now: the re-check fetched.
	if err := k.landSkipped(ctx); err != nil {
		return res, err
	}
	// The re-gates earlier passes queued as gate commands: done re-publishes, failed queues the
	// fixer, skipped is queued again.
	if k.QueueWork {
		if err := k.endedGates(ctx); err != nil {
			return res, err
		}
	}

	// KP7 for the branches the sync re-gated: their gate is red, so the fixer runs (or is
	// queued, with QueueWork).
	for _, gr := range sr.GateRed {
		t, err := k.Store.GetTask(ctx, gr.TaskID)
		if err != nil {
			return res, err
		}
		// The gate ran after the pass's re-check: a task merged meanwhile is landed, not fixed
		// and re-published.
		if landed, err := k.landedMeanwhile(ctx, t.ID, "running the fixer"); err != nil {
			return res, err
		} else if landed {
			continue
		}
		if k.QueueWork {
			if err := k.queueGateFix(ctx, t, gr.Gate); err != nil {
				return res, err
			}
			continue
		}
		release, ok := k.agentSlot(t.ID)
		if !ok {
			continue
		}
		if err := func() error {
			defer release()
			return k.withClaim(ctx, t.ID, t.Status, func() error {
				_, err := k.fix(ctx, t, gr.Gate, store.IsPublished(t.Status))
				return err
			})
		}(); err != nil {
			return res, err
		}
	}
	// A CI fix that changed nothing is put back as published, with its CI read again, before
	// the queue drains: the drain would publish it again too, but keep the red recorded before
	// the fix.
	if k.Cfg.Status != "" {
		if err := k.restoreNoChangeFixes(ctx); err != nil {
			return res, err
		}
	}
	// Approved tasks publish last, once their parents are synced, restacked and fixed.
	if err := k.queue(ctx); err != nil {
		return res, err
	}
	// Merges are detected before the hook retries, which skip the tasks that landed.
	if err := k.watchMerges(ctx); err != nil {
		return res, err
	}
	// The base head is read after the landings and merges of the pass. A failure is reported
	// and the pass goes on.
	k.steps.set("base CI", "")
	err = k.watchBase(ctx)
	k.steps.set("", "")
	if err != nil {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		res.BaseWatchError = fmt.Sprintf("watching the base CI failed: %v; the base CI state is unchanged, fix the cause and the next pass reads it again", err)
		if o.Stderr != nil {
			fmt.Fprintln(o.Stderr, res.BaseWatchError)
		}
	}
	// A publish hook that failed and opened no PR runs again, at most once per pass and
	// backing off while it keeps failing the same way.
	if err := k.hookRetryFailed(ctx); err != nil {
		return res, err
	}
	// The children of landed tasks that were not re-published are stale: failing merge-order.
	if err := k.staleMergeOrder(ctx); err != nil {
		return res, err
	}
	// Last, so that restacked and re-published tasks are queried at their new head.
	if err := k.pollCI(ctx); err != nil {
		return res, err
	}
	// Confirmed PR comments send their task back; new ones are only stored.
	if _, err := prcomments.Poll(ctx, prcomments.Options{Store: o.Store, Cfg: o.Cfg, Root: o.Paths.Root, Goal: o.Goal, Out: o.Out, Stderr: o.Stderr, Now: o.Now}); err != nil {
		return res, err
	}
	if err := k.actOnCI(ctx); err != nil {
		return res, err
	}
	// A failure an older CI fixer found nothing to fix is re-run once.
	if err := k.ciRerunAfterNothing(ctx); err != nil {
		return res, err
	}
	// Jobs cancelled before they got a runner are re-run, a few times per head.
	if err := k.ciRerunNoRunner(ctx); err != nil {
		return res, err
	}
	// A cancelled CI run is re-run, once per head.
	if err := k.ciRerunCancelled(ctx); err != nil {
		return res, err
	}
	if res.CIReruns, err = k.ciReruns(ctx); err != nil {
		return res, err
	}
	// After everything that may answer a wait: what is left dead is recorded.
	if err := k.recordDeadWaits(ctx); err != nil {
		return res, err
	}
	return res, nil
}

// pollCI runs the CI status query (cistatus.Poll) for the published tasks, adds the changes
// it reports to the result, reports the tasks it failed for (in k.pollFailed) and then applies
// the CI results recorded earlier to the tasks the query did not ask about.
func (k *keeper) pollCI(ctx context.Context) error {
	k.steps.set("CI status", "CI probes")
	changes, err := cistatus.Poll(ctx, cistatus.Options{Store: k.Store, Cfg: k.Cfg, Root: k.Paths.Root, Goal: k.Goal, Out: k.Out, Stderr: k.Stderr, Now: k.Now})
	k.res.CI = append(k.res.CI, changes...)
	k.steps.set("", "")
	if k.pollFailed, err = cistatus.ReportFailures(ctx, err, k.Stderr, k.Out); err != nil {
		return err
	}
	// Results recorded earlier set the status of tasks the poll did not ask about.
	if err := k.applyRecordedCI(ctx); err != nil {
		return err
	}
	return k.findNoCIRuns(ctx)
}

// actOnCI acts on the CI status pollCI recorded: green, re-published tasks whose dependencies
// all landed leave draft (readyForReview), and failed CI is sent back or queued (fixCI).
func (k *keeper) actOnCI(ctx context.Context) error {
	if err := k.readyForReview(ctx); err != nil {
		return err
	}
	return k.fixCI(ctx)
}

// applyRecordedCI makes the published tasks ci-green or ci-red from the CI results already
// recorded for their published heads, printing one line per changed task. The tasks it fails
// for are reported and added to k.pollFailed.
func (k *keeper) applyRecordedCI(ctx context.Context) error {
	changed, applyErr := cistatus.ApplyRecorded(ctx, k.Store, k.Goal)
	for _, id := range changed {
		t, err := k.Store.GetTask(ctx, id)
		if err != nil {
			return fmt.Errorf("read the status of %s set from its recorded CI result: %w", id, err)
		}
		if k.Out != nil {
			fmt.Fprintf(k.Out, "%s: %s (CI result recorded earlier)\n", id, t.Status)
		}
	}
	// A task the poll failed for is reported already.
	if joined, ok := applyErr.(interface{ Unwrap() []error }); ok {
		var rest []error
		for _, e := range joined.Unwrap() {
			var te *cistatus.TaskError
			if !errors.As(e, &te) || !slices.Contains(k.pollFailed, te.TaskID) {
				rest = append(rest, e)
			}
		}
		applyErr = errors.Join(rest...)
	}
	failed, err := cistatus.ReportFailures(ctx, applyErr, k.Stderr, k.Out)
	k.pollFailed = append(k.pollFailed, failed...)
	return err
}

// stepRouter sends the pipeline's progress lines of a task restacked in a pipelined goal to the
// task's step, so that they come out in stack order; the lines of other tasks go to out. It is
// the pipeline's Progress, which names each line's task.
type stepRouter struct {
	out   io.Writer
	mu    sync.Mutex
	steps map[string]io.Writer
}

func (r *stepRouter) add(id string, w io.Writer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.steps[id] = w
}

// reset forgets the steps of the previous round.
func (r *stepRouter) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.steps = map[string]io.Writer{}
}

// progress writes line, a progress line about task taskID, to the task's step or else to out.
func (r *stepRouter) progress(taskID, line string) {
	r.mu.Lock()
	w := r.steps[taskID]
	r.mu.Unlock()
	if w == nil {
		w = r.out
	}
	io.WriteString(w, line)
}

// withClaim is claimwork.Worker.WithClaim for task id, except that a task that landed or was
// dropped while the pass worked on it (a *claimwork.GoneError for id) is skipped, not an error.
func (k *keeper) withClaim(ctx context.Context, id, status string, fn func() error) error {
	return k.skipGone(id, k.claims().WithClaim(ctx, id, status, fn))
}

// skipGone returns err, unless it says that task id landed or was dropped during the pass
// (claimwork.GoneError): the task is then skipped and nil returned.
func (k *keeper) skipGone(id string, err error) error {
	var gone *claimwork.GoneError
	if !errors.As(err, &gone) {
		return err
	}
	// Another task (a parent, a child) that landed meanwhile is skipped the same way.
	k.skip(gone.TaskID, gone.Status+" during the pass")
	return nil
}

// agentSlot asks TryAgent for an agent slot for task id; a nil TryAgent always grants one.
// Without a slot the task is listed as skipped and ok is false. release is called exactly once.
func (k *keeper) agentSlot(id string) (release func(), ok bool) {
	if k.TryAgent == nil {
		return func() {}, true
	}
	rel, ok := k.TryAgent(id)
	if !ok {
		k.skip(id, noAgentSlot)
		return nil, false
	}
	var once sync.Once
	return func() { once.Do(rel) }, true
}

func (k *keeper) skip(id, reason string) {
	k.res.Skipped = append(k.res.Skipped, Skipped{TaskID: id, Reason: reason})
	k.claims().Logf("%s: skipped: %s", id, reason)
}

// baseCommits summarises the commits in each of tips that the branch head lacks, for the
// resolver's prompt.
func (k *keeper) baseCommits(ctx context.Context, from string, tips ...string) ([]prompt.BaseCommit, error) {
	var out []prompt.BaseCommit
	seen := map[string]bool{}
	for _, tip := range tips {
		sums, err := gitx.CommitSummaries(ctx, k.Paths.Root, from, tip)
		if err != nil {
			return nil, err
		}
		for _, c := range sums {
			if !seen[c.SHA] {
				seen[c.SHA] = true
				out = append(out, prompt.BaseCommit{SHA: c.SHA, Subject: c.Subject, Trailers: strings.Join(c.Trailers, "\n")})
			}
		}
	}
	return out, nil
}

// approvalCurrent reports whether t's approval is of its latest attempt.
func (k *keeper) approvalCurrent(ctx context.Context, t store.Task) (bool, error) {
	if !t.Approved {
		return false, nil
	}
	n, err := k.Store.MaxAttemptN(ctx, t.ID)
	if err != nil {
		return false, fmt.Errorf("%s: read its latest attempt: %w", t.ID, err)
	}
	return t.ApprovedAttempt >= n, nil
}

// noSlotStep is the failed step of a resolve that had no agent slot; undo then puts the branch
// back without blocking the task (agentSlot listed it as skipped).
const noSlotStep = "waiting for an agent slot"

// resolve asks the resolver agent to resolve the conflicted files in wt and checks no
// conflict markers are left. The returned step and detail say what failed. The agent runs
// only with a slot from TryAgent, released once it has finished; without one the step is
// noSlotStep.
func (k *keeper) resolve(ctx context.Context, t store.Task, wt, onto string, baseCommits []prompt.BaseCommit, files []string) (step string, marked []string, detail string) {
	release, ok := k.agentSlot(t.ID)
	if !ok {
		return noSlotStep, files, noAgentSlot
	}
	defer release()
	in := prompt.ResolverInput{Task: t.Spec, BaseCommits: baseCommits, Onto: onto,
		NarrowCheck: k.Pipeline.Cfg.NarrowCheck, VerifyHint: k.Pipeline.Cfg.VerifyHint}
	for _, f := range files {
		h, err := gitx.ConflictHunks(ctx, wt, f)
		if err != nil {
			return "reading the conflicts", files, err.Error()
		}
		in.Conflicts = append(in.Conflicts, prompt.ConflictFile{Path: f, Hunks: h})
	}
	out, err := k.Pipeline.Resolve(pipeline.WithAttemptOrigin(ctx, store.OriginKeepResolve), t.ID, in, wt)
	if err != nil {
		return "the resolver", files, err.Error()
	}
	if out.Stop != "" {
		return "the resolver", files, "it stopped: " + out.Stop
	}
	if out.Reason != "" {
		return "the resolver", files, out.Reason
	}
	left, err := gitx.HasConflictMarkers(ctx, wt, files)
	if err != nil {
		return "checking the resolution", files, err.Error()
	}
	if len(left) > 0 {
		return "the resolver", left, "conflict markers are left"
	}
	return "", nil, ""
}

// rebase moves the task's own commits onto tip with the restack engine (restack.Move, KP6):
// rerere first, then the resolver agent once. A failed move puts the branch back where it was
// and blocks the task as a restack block, which a later keep retries. A finished move is
// settled: the gate (and after the resolver the verifier) run once the worktree is released.
func (k *keeper) rebase(ctx context.Context, t store.Task, br store.Branch, onto, tip string, landed bool) error {
	// Another step of the pass may have landed it since it was read.
	if err := k.claims().Gone(ctx, t.ID); err != nil {
		return err
	}
	if err := k.claims().Activity(ctx, t.ID, "restack"); err != nil {
		return err
	}
	k.steps.set("restack "+t.ID, "")
	defer k.steps.set("", "")
	ro := restack.Options{Pipeline: k.Pipeline, Store: k.Store, Cfg: k.Cfg, Claims: k.claims(), Origin: store.OriginKeepResolve, Verify: false, Now: k.Now}
	// Read before the move, whose resolver and verifier add attempts.
	current, err := k.approvalCurrent(ctx, t)
	if err != nil {
		return err
	}
	res, skipped, err := k.moveWithSlot(ctx, ro, t, br, restack.Target{Onto: onto, OntoSHA: tip, Landed: landed})
	if err != nil {
		return k.ops().MoveFailed(ctx, t, br, "moving", onto, tip, err)
	}
	if skipped {
		return nil // no agent slot for the resolver: the task is as it was
	}
	if res.Blocked {
		return nil // the engine blocked the task and said why
	}
	if res.UpToDate {
		if !claimwork.RestackBlocked(t) && !landed {
			return nil
		}
		// The branch already contains tip: record it as the task's base (off a landed parent,
		// the base branch) and give the task its status back; a published task is re-published.
		if landed {
			br.Base = k.Cfg.BaseBranch
		}
		br.BaseSHA = tip
		if err := k.Store.SetBranchBase(ctx, br.TaskID, br.Base, br.BaseSHA); err != nil {
			return fmt.Errorf("%s already contains %s (%s) but recording it as its base failed: %w", t.ID, onto, strx.Short(tip), err)
		}
		if claimwork.FlakyHeld(t, br) {
			return nil // its gate was flaky at this head: not run again
		}
		return k.unblock(ctx, t)
	}
	old := res.Old
	return k.settle(ctx, t, old, res.New, restacked{onto: onto, tip: tip, oldStart: res.OldStart, agent: res.Agent, rerere: res.Rerere, recorded: true, keepApproval: current, landed: landed},
		func(step string, files []string, detail string) error {
			return k.undo(ctx, t, old, false, "rebasing onto "+onto, tip, step, files, detail)
		})
}

// moveWithSlot moves t; with a TryAgent it first moves without an agent, and a move that
// stopped on a conflict (left untouched) is done again with the resolver only when TryAgent
// hands out a slot, released once the move has finished. skipped reports a task left as it
// was (listed in Result.Skipped) because no slot was free.
func (k *keeper) moveWithSlot(ctx context.Context, ro restack.Options, t store.Task, br store.Branch, tg restack.Target) (_ restack.Result, skipped bool, _ error) {
	if k.TryAgent == nil || ro.Pipeline == nil {
		res, err := restack.Move(ctx, ro, t, br, tg)
		return res, false, err
	}
	probe := ro
	probe.Pipeline, probe.Verify, probe.Gate, probe.ReturnConflict = nil, false, nil, true
	res, err := restack.Move(ctx, probe, t, br, tg)
	if err != nil || res.Conflict == nil {
		return res, false, err
	}
	release, ok := k.agentSlot(t.ID)
	if !ok {
		return res, true, nil
	}
	defer release()
	res, err = restack.Move(ctx, ro, t, br, tg)
	return res, false, err
}

// retryAdvice ends the reason a failed restack blocks a task with.
const retryAdvice = "run `mill keep` or `mill run --retry-blocked` to try again"

// undo puts the branch back at old and blocks t because step of what (a move onto tip)
// failed. A block during the restack itself (inRestack) is retried by later syncs and keeps; a
// failed check of a finished restack waits for `mill run --retry-blocked`.
func (k *keeper) undo(ctx context.Context, t store.Task, old store.Branch, inRestack bool, what, tip, step string, files []string, detail string) error {
	// A task that landed meanwhile is neither put back nor blocked.
	if err := k.claims().Gone(ctx, t.ID); err != nil {
		return err
	}
	if err := restack.Restore(ctx, k.Store, old); err != nil {
		return fmt.Errorf("%s: %s failed (%s: %s) and the branch could not be restored: %w", t.ID, what, step, detail, err)
	}
	if strings.HasPrefix(step, noSlotStep) {
		return nil // no agent slot for the resolver: the task stays as it was, skipped
	}
	where := ""
	if len(files) > 0 {
		where = " in " + strings.Join(files, ", ")
	}
	reason := fmt.Sprintf("keeper: %s (%s) failed at %s%s: %s; the branch is unchanged; %s",
		what, strx.Short(tip), step, where, detail, retryAdvice)
	if inRestack {
		return k.claims().BlockRestack(ctx, t, reason)
	}
	return k.claims().Block(ctx, t.ID, reason)
}

// waitRestack puts the branch of the claimed fan-in task t back at old and records that t
// waits to restack for reason (Task.RestackWait) instead of blocking it: a parent has not
// moved onto its own new base yet, and the next pass retries it.
func (k *keeper) waitRestack(ctx context.Context, t store.Task, old store.Branch, what, reason string) error {
	// A task that landed meanwhile is neither put back nor marked.
	if err := k.claims().Gone(ctx, t.ID); err != nil {
		return err
	}
	if err := restack.Restore(ctx, k.Store, old); err != nil {
		return fmt.Errorf("%s: %s failed (%s) and the branch could not be restored: %w", t.ID, what, reason, err)
	}
	if err := k.Store.SetRestackWait(ctx, t.ID, reason); err != nil {
		if gerr := k.claims().Gone(ctx, t.ID); gerr != nil {
			return gerr
		}
		return fmt.Errorf("%s: %w", t.ID, err)
	}
	k.res.Waiting = append(k.res.Waiting, syncer.Waiting{TaskID: t.ID, Reason: reason})
	k.claims().Logf("%s: %s; the branch is unchanged, the next pass retries it", t.ID, reason)
	return nil
}

// ops are the restack helpers shared with sync, with the keeper's prefix and texts, reporting
// into the pass's current result.
func (k *keeper) ops() syncer.RestackOps {
	so := syncer.Options{Store: k.Store, Cfg: k.Cfg, Paths: k.Paths, Host: k.Host, Out: k.Out,
		Stderr: k.Stderr, Now: k.Now, Claimer: k.Claimer}
	return syncer.RestackOps{Store: k.Store, Worker: k.claims(), Cfg: k.Cfg, Paths: k.Paths,
		Prefix: "keeper:", MoveAdvice: "; " + retryAdvice,
		LandPublished: syncer.LandPublished(so, func(l syncer.Landed) {
			k.res.Sync.Landed = append(k.res.Sync.Landed, l)
		}),
		OnRepublished:    func(rp syncer.Republished) { k.res.Republished = append(k.res.Republished, rp) },
		OnNeedsRepublish: func(nr syncer.NeedsRepublish) { k.res.NeedsRepublish = append(k.res.NeedsRepublish, nr) }}
}

// unblock gives t, blocked by a restack and already on its base, back the status it had; a
// published task is re-published (its gate re-run first when it did not pass at the head).
func (k *keeper) unblock(ctx context.Context, t store.Task) error {
	t, _, err := k.ops().RestoreStatus(ctx, t)
	if err != nil || !store.IsPublished(t.Status) {
		return err
	}
	return k.republish(ctx, t.ID)
}

// restacked describes a finished rebase or fan-in restack for settle.
type restacked struct {
	onto, tip, oldStart string
	agent               bool // the resolver agent resolved at least one stop
	rerere              int  // stops rerere resolved
	recorded            bool // the restack engine recorded the task-restacked event
	keepApproval        bool // the approval was of the latest attempt before the move
	landed              bool // moved off a landed parent onto the base branch
}

// settle records the restacked branch br (formerly old) and checks it: after the resolver the
// gate and the verifier run and a failure goes through fail; otherwise the gate runs and a red
// gate goes to the fixer. A published task is re-published. In a pipelined goal the checks
// run in the background (gateAndPublish) while the next task is restacked.
func (k *keeper) settle(ctx context.Context, t store.Task, old, br store.Branch, r restacked, fail func(step string, files []string, detail string) error) error {
	by := ResolvedByNone
	switch {
	case r.agent:
		by = ResolvedByAgent
	case r.rerere > 0:
		by = ResolvedByRerere
	}

	if err := k.Store.SetBranchHead(ctx, br); err != nil {
		return fail("recording the new head", nil, err.Error())
	}
	// A task blocked by an earlier restack gets back the status it had.
	t, _, err := k.ops().RestoreStatus(ctx, t)
	if err != nil {
		return err
	}
	if k.step != nil {
		k.step.Defer(func(ctx, gctx context.Context) (bool, error) {
			ok, err := k.gateAndPublish(ctx, gctx, t, old, br, r, by, fail)
			var gone *claimwork.GoneError
			if errors.As(err, &gone) && gone.TaskID == t.ID {
				// It landed while its gate or publish ran: its children were restacked onto a
				// head that is gone. Marked stale, they are restacked again, onto the base,
				// instead of being blocked for its sake.
				k.step.MarkStale()
				return true, k.skipGone(t.ID, err)
			}
			return ok, err
		})
		return nil
	}
	_, err = k.gateAndPublish(ctx, ctx, t, old, br, r, by, fail)
	return err
}

// parentFailedReason is why a restacked task was neither gated nor published.
func parentFailedReason(onto, parent string) string {
	return fmt.Sprintf("keeper: not gated or re-published after rebasing onto %s because the gate of its parent %s failed; every sync retries it once %s is green again",
		onto, parent, parent)
}

// gateAndPublish checks the restacked branch br (formerly old), with gctx for its gate
// (cancelled when a parent's gate fails), and re-publishes a published task. ok reports
// whether it ended green, so that its children may be published. A task whose parent's gate
// failed is neither gated nor published; one whose gate was flaky is held. The claim's move
// phase says what is being done and is cleared at the end.
func (k *keeper) gateAndPublish(ctx, gctx context.Context, t store.Task, old, br store.Branch, r restacked, by string, fail func(step string, files []string, detail string) error) (_ bool, err error) {
	defer func() {
		err = k.ops().ClearMovePhase(ctx, t.ID, err)
	}()
	newHead := br.HeadSHA
	wasPublished := store.IsPublished(t.Status)
	// restack_gate = "ci": a published task, or an approved verified one moved off its landed
	// parent, is pushed once restacked, CI being its check (deferGateToCI) unless the move
	// resolved a conflict.
	ciPush := k.Cfg.RestackGateCI() && (wasPublished || (r.landed && t.Status == store.TaskVerified && r.keepApproval))
	// Another step of the pass may have landed it since it was restacked.
	if err := k.claims().Gone(ctx, t.ID); err != nil {
		return false, err
	}
	// Its review may have merged since the pass's sync: it is landed, not gated and re-published.
	if wasPublished {
		landed, err := k.landedMeanwhile(ctx, t.ID, "re-gating it after the restack")
		if err != nil {
			return false, err
		}
		if landed {
			if k.step != nil {
				// Its children were restacked onto a head that is gone: restack them again.
				k.step.MarkStale()
			}
			return true, nil
		}
	}
	po, actErr := k.gateOptions(ctx, t.ID)
	var flaky *publish.FlakyGateError // the gate was flaky: the task is held
	if r.agent {
		// The agent changed code: the gate and the verifier both check it.
		if err := k.claims().Activity(ctx, t.ID, "waiting for gate"); err != nil {
			return false, err
		}
		if err := k.ops().SetMovePhase(ctx, t.ID, store.MovePhaseGating); err != nil {
			return false, err
		}
		g, err := k.gateAtHead(ctx, gctx, po, t, br)
		if *actErr != nil {
			return false, *actErr
		}
		if parent, perr := syncer.FailedParent(ctx, k.step); perr != nil || parent != "" {
			if perr != nil {
				return false, errors.Join(perr, err)
			}
			return false, fail("the gate", nil, parentFailedReason(r.onto, parent))
		}
		if stale, err := k.staleParent(ctx, t, newHead); err != nil || stale {
			return false, err
		}
		if err != nil && !errors.As(err, &flaky) {
			return false, fail("the gate", nil, err.Error())
		}
		if flaky == nil && !g.Passed {
			return false, fail("the gate", nil, "it failed after the resolution:\n"+publish.FailedCommands(g))
		}
		if err := k.claims().Activity(ctx, t.ID, "verify"); err != nil {
			return false, err
		}
		if err := k.ops().SetMovePhase(ctx, t.ID, store.MovePhaseVerifying); err != nil {
			return false, err
		}
		v, stop, err := k.Pipeline.Verify(pipeline.WithAttemptOrigin(ctx, store.OriginKeepResolve), t.ID)
		if err != nil {
			return false, fail("the verifier", nil, err.Error())
		}
		if stop != "" {
			return false, fail("the verifier", nil, "it stopped: "+stop)
		}
		if v.Verdict != "pass" {
			return false, fail("the verifier", nil, fmt.Sprintf("verdict %s: %s", v.Verdict, strx.OneLine(v.Summary)))
		}
		if r.keepApproval && t.Status == store.TaskVerified {
			n, err := k.Store.MaxAttemptN(ctx, t.ID)
			if err != nil {
				return false, fmt.Errorf("%s: read its latest attempt to keep its approval: %w", t.ID, err)
			}
			if err := k.Store.KeepApproval(ctx, t.ID, n, "keeper: its conflict with the base was resolved and passed the gate and the verifier"); err != nil {
				return false, fmt.Errorf("%s: %w; approve it again with `mill review approve %s`", t.ID, err, t.ID)
			}
		}
		if flaky == nil {
			br.GateSHA = newHead
			if err := k.Store.SetBranchGate(ctx, br.TaskID, br.GateSHA); err != nil {
				return false, fail("recording the new head", nil, err.Error())
			}
		}
	}

	goalID, _ := store.SplitTaskID(t.ID)
	data := map[string]string{"onto": r.onto, "onto_sha": r.tip, "old_start": r.oldStart, "old_head": old.HeadSHA, "new_head": newHead, "resolved_by": by}
	if br.StartSHA != r.tip {
		data["new_start"] = br.StartSHA
	}
	if !r.recorded {
		if _, err := k.Store.AppendEvent(ctx, "task-restacked", goalID, t.ID, data); err != nil {
			return false, err
		}
	}
	k.res.Rebased = append(k.res.Rebased, Rebased{TaskID: t.ID, Onto: r.onto, OntoSHA: r.tip, OldHead: old.HeadSHA, NewHead: newHead, ResolvedBy: by})
	switch by {
	case ResolvedByAgent:
		k.res.ResolvedAgent = append(k.res.ResolvedAgent, t.ID)
	case ResolvedByRerere:
		k.res.ResolvedRerere = append(k.res.ResolvedRerere, t.ID)
	}
	k.claims().Logf("%s: rebased onto %s (%s), head %s -> %s (resolved by %s)", t.ID, r.onto, strx.Short(r.tip), strx.Short(old.HeadSHA), strx.Short(newHead), by)
	if flaky != nil {
		// The verifier passed the resolution, which stays: only its flaky gate holds the task.
		return false, k.claims().Hold(ctx, t, flaky)
	}

	if !r.agent {
		// Never gated onto a parent that is about to change: its work restacks the task again.
		// A task gated locally gates alongside its parents in the stack (their failures cancel
		// it); one deferred to CI or queued waits for them first.
		wait := k.QueueWork || ciPush
		if parent, why, err := k.parentPending(ctx, t.ID, wait); err != nil || parent != "" {
			if err != nil {
				return false, err
			}
			k.claims().Logf("%s: not gated yet: its parent %s %s; left for its parent's work to finish", t.ID, parent, why)
			return true, nil
		}
	}
	if !r.agent && ciPush && (wasPublished || r.rerere == 0) {
		// restack_gate = "ci": the review's CI checks the re-published head instead. A verified
		// task whose move needed rerere is gated locally first.
		return k.deferGateToCI(ctx, t, br, r, po)
	}
	if !r.agent && k.QueueWork {
		// The gate is a queued gate command; a later pass re-publishes on its end (endedGates).
		return true, k.queueGate(ctx, t.ID, newHead)
	}
	if !r.agent {
		// KP3: after a rebase without the agent the gate is re-run, the verifier is not.
		if err := k.claims().Activity(ctx, t.ID, "waiting for gate"); err != nil {
			return false, err
		}
		if err := k.ops().SetMovePhase(ctx, t.ID, store.MovePhaseGating); err != nil {
			return false, err
		}
		g, err := k.gateAtHead(ctx, gctx, po, t, br)
		if *actErr != nil {
			return false, *actErr
		}
		if parent, perr := syncer.FailedParent(ctx, k.step); perr != nil || parent != "" {
			if perr != nil {
				return false, errors.Join(perr, err)
			}
			return false, k.claims().BlockRestack(ctx, t, parentFailedReason(r.onto, parent))
		}
		if stale, serr := k.staleParent(ctx, t, newHead); serr != nil || stale {
			return false, serr
		}
		if errors.As(err, &flaky) {
			return false, k.claims().Hold(ctx, t, flaky)
		}
		if err != nil {
			return false, k.claims().Block(ctx, t.ID, fmt.Sprintf("keeper: the gate could not be re-run after the rebase: %v", err))
		}
		if !g.Passed {
			// A fixed task is green again (at a new head, which its stale children are
			// restacked onto in another round). Without an agent slot the fixer does not
			// start: the task is skipped, not green.
			release, ok := k.agentSlot(t.ID)
			if !ok {
				return false, nil
			}
			defer release()
			return k.fix(ctx, t, g, wasPublished)
		}
		br.GateSHA = newHead
		if err := k.Store.SetBranchGate(ctx, br.TaskID, br.GateSHA); err != nil {
			return false, fmt.Errorf("record the gate result of %s at %s: %w", t.ID, strx.Short(newHead), err)
		}
	}
	if !wasPublished && !ciPush {
		return true, nil
	}
	return true, k.republish(ctx, t.ID)
}

// GateDeferredToCIEvent records that a restacked published task was re-published without a
// local gate run: the review's CI checks its new head (restack_gate = "ci").
const GateDeferredToCIEvent = "gate-deferred-to-ci"

// deferGateToCI re-publishes the published task t (or publishes the approved verified one moved
// off its landed parent), restacked without the resolver to br's
// head, without running the gate locally: the status hook reads the review's CI at the new
// head, and a failure there sends the task back when ci_fix is on (fixCI). A gate that already
// passed on the same tree is reused first; gate_sha is set only then.
func (k *keeper) deferGateToCI(ctx context.Context, t store.Task, br store.Branch, r restacked, po publish.Options) (bool, error) {
	newHead := br.HeadSHA
	g, reused, err := k.reusedGateAtHead(ctx, po, t, br)
	if parent, perr := syncer.FailedParent(ctx, k.step); perr != nil || parent != "" {
		if perr != nil {
			return false, errors.Join(perr, err)
		}
		return false, k.claims().BlockRestack(ctx, t, parentFailedReason(r.onto, parent))
	}
	if stale, serr := k.staleParent(ctx, t, newHead); serr != nil || stale {
		return false, serr
	}
	if err != nil {
		return false, k.claims().Block(ctx, t.ID, fmt.Sprintf("keeper: the restacked head could not be checked for a reusable gate: %v", err))
	}
	if reused && g.Passed {
		br.GateSHA = newHead
		if err := k.Store.SetBranchGate(ctx, br.TaskID, br.GateSHA); err != nil {
			return false, fmt.Errorf("record the gate result of %s at %s: %w", t.ID, strx.Short(newHead), err)
		}
		return true, k.republish(ctx, t.ID)
	}
	goalID, _ := store.SplitTaskID(t.ID)
	if _, err := k.Store.AppendEvent(ctx, GateDeferredToCIEvent, goalID, t.ID, map[string]string{"head": newHead, "onto": r.onto, "onto_sha": r.tip}); err != nil {
		return false, fmt.Errorf("record that the gate of %s at %s is deferred to CI: %w", t.ID, strx.Short(newHead), err)
	}
	k.claims().Logf("%s: gate deferred to CI at %s (restack_gate = \"ci\")", t.ID, strx.Short(newHead))
	return true, k.republishWith(ctx, t.ID, true)
}

// reusedGateAtHead reuses a gate that already passed on the tree of br's head, holding its
// worktree while it reads it; reused is false when there is none. No gate command runs.
func (k *keeper) reusedGateAtHead(ctx context.Context, po publish.Options, t store.Task, br store.Branch) (g gate.Result, reused bool, err error) {
	err = claimwork.LockWorktree(ctx, br.Worktree, br.Name, func(lctx context.Context) (err error) {
		g, reused, err = publish.ReusedGateAtHead(lctx, po, t, br, "keeper")
		return err
	})
	return g, reused, err
}

// gateAtHead re-runs the gate of the restacked task t at br's head with po, holding its
// worktree while the gate reads it. gctx, cancelled when a parent's gate fails, stops the gate
// only once its git reads in the worktree are done (when it starts waiting for a gate slot):
// git killed in the middle of a command can leave the worktree's index.lock behind, which
// then fails the next restack of the task.
func (k *keeper) gateAtHead(ctx, gctx context.Context, po publish.Options, t store.Task, br store.Branch) (gate.Result, error) {
	var g gate.Result
	step := "keeper gate " + t.ID
	k.steps.set(step, "")
	defer k.steps.set("", "")
	po.LoadProbe = k.steps.loadProbe(step, po.LoadProbe, po.Cfg)
	err := claimwork.LockWorktree(ctx, br.Worktree, br.Name, func(lctx context.Context) (err error) {
		rctx, cancel := context.WithCancel(lctx)
		defer cancel()
		stop := func() bool { return false }
		defer func() { stop() }()
		activity := po.GateActivity
		po.GateActivity = func(act string) error {
			switch act {
			case "waiting for gate":
				k.steps.set(step, "gate slot")
			case "gate":
				k.steps.set(step, "")
			}
			if act == "waiting for gate" {
				stop()
				if gctx.Err() != nil {
					cancel()
				} else {
					stop = context.AfterFunc(gctx, cancel)
				}
			}
			if activity == nil {
				return nil
			}
			return activity(act)
		}
		g, err = publish.GateAtHead(rctx, po, t, br, "keeper")
		if err == nil && gctx.Err() != nil {
			err = fmt.Errorf("gate re-run interrupted: %w", gctx.Err())
		}
		return err
	})
	return g, err
}

// fix runs the fixer for a task whose gate turned red after a restack (KP7): the gate
// failure becomes the findings of an implement attempt.
// fixed reports whether the fixer got the task verified again.
func (k *keeper) fix(ctx context.Context, t store.Task, g gate.Result, wasPublished bool) (fixed bool, err error) {
	if recorded, err := k.recordGateFailure(ctx, t.ID, g); err != nil || !recorded {
		return false, err
	}
	return k.fixRecorded(ctx, t, wasPublished)
}

// recordGateFailure records the red gate g of the claimed task id as the findings of its
// fixer. A failure to record them blocks the task and recorded is false.
func (k *keeper) recordGateFailure(ctx context.Context, id string, g gate.Result) (recorded bool, err error) {
	if err := k.Pipeline.RecordGateFailure(ctx, id, g); err != nil {
		return false, k.claims().Block(ctx, id, fmt.Sprintf("keeper: the gate failed after the restack and its failure could not be recorded for the fixer: %v", err))
	}
	return true, nil
}

// withGateExecutor runs fn, the fixer's pipeline run, with a gate executor to wait on for the
// gate commands it queues. Under a run (the scheduler's or `mill task run`'s) the pipeline
// already has one (pipeline.WithGateEnd) and fn runs as is. Otherwise (a pass run inline, as
// `mill keep` does) a gatecmd.Executor runs the queued gate commands while fn runs, and its
// end is fn's gate end; an error of the executor ends fn and is returned.
func (k *keeper) withGateExecutor(ctx context.Context, fn func(context.Context) error) error {
	if k.Pipeline.HasGateEnd(ctx) {
		return fn(ctx)
	}
	h := k.Pipeline.Host
	if h == nil {
		h = k.Host
	}
	ex := &gatecmd.Executor{
		// The pipeline's config, as its inline gate had.
		Deps: gatecmd.Deps{Store: k.Store, Config: func() config.Config { return k.Pipeline.Cfg }, Paths: k.Paths, Host: h, Now: k.Now,
			Log: k.Pipeline.Out, Home: k.Pipeline.Home},
		Claimer: store.NewClaimer("gate"),
	}
	runCtx, stopRun := context.WithCancel(ctx)
	defer stopRun()
	exCtx, stopExec := context.WithCancel(ctx)
	defer stopExec()
	end := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		err := ex.Run(exCtx)
		close(end)
		if err != nil {
			stopRun()
		}
		done <- err
	}()
	err := fn(pipeline.WithGateEnd(runCtx, end))
	stopExec()
	if exErr := <-done; exErr != nil {
		return errors.Join(fmt.Errorf("the gate executor of the fixer failed: %w; check that the mill database is readable and run the keeper again", exErr), err)
	}
	return err
}

// fixRecorded is fix once the gate failure is recorded as the fixer's findings.
func (k *keeper) fixRecorded(ctx context.Context, t store.Task, wasPublished bool) (fixed bool, err error) {
	if err := k.claims().Activity(ctx, t.ID, "fix"); err != nil {
		return false, err
	}
	// The gate of the move is over: the fixer is not a step of it.
	if err := k.ops().ClearMovePhase(ctx, t.ID, nil); err != nil {
		return false, err
	}
	k.claims().Logf("%s: the gate failed after the restack; running the fixer", t.ID)
	before, approved, err := k.approvedHead(ctx, t.ID, wasPublished)
	if err != nil {
		return false, err
	}
	var out pipeline.Outcome
	if err := k.lockTask(ctx, t.ID, func(lctx context.Context) (err error) {
		return k.withGateExecutor(lctx, func(rctx context.Context) error {
			if out, err = k.Pipeline.Run(pipeline.WithAttemptOrigin(rctx, store.OriginKeepFix), t.ID); err != nil {
				return fmt.Errorf("fixer for %s: %w", t.ID, err)
			}
			return nil
		})
	}); err != nil {
		return false, err
	}
	if out.Status != store.TaskVerified {
		// The pipeline already recorded the task's status and reason.
		k.res.Blocked = append(k.res.Blocked, Blocked{TaskID: t.ID, Reason: "keeper: the fixer did not get the gate green: " + out.Reason})
		k.claims().Logf("%s: blocked: the fixer did not get the gate green: %s", t.ID, out.Reason)
		return false, nil
	}
	// A review merged while the fixer ran lands the task: nothing is re-published.
	if landed, err := k.mergedDuringFix(ctx, t.ID); err != nil || landed {
		return false, err
	}
	k.res.Fixed = append(k.res.Fixed, t.ID)
	k.claims().Logf("%s: fixed at %s", t.ID, strx.Short(out.HeadSHA))
	if approved {
		if err := k.settleApproval(ctx, t.ID, before, out.HeadSHA); err != nil {
			return false, err
		}
	}
	if !wasPublished {
		return true, nil
	}
	// The fixer kept the approval while it ran (for recovery should it be killed); a
	// published task's new code is reviewed on its updated pull request.
	if err := k.Store.ClearApproval(ctx, t.ID, "keeper: the fixer changed the published task"); err != nil {
		return true, fmt.Errorf("%s: %w", t.ID, err)
	}
	if err := k.republish(ctx, t.ID); err != nil {
		return true, err
	}
	// A flaky gate in the re-publish holds the task: it is not green for its children.
	now, err := k.Store.GetTask(ctx, t.ID)
	if err != nil {
		return true, fmt.Errorf("%s: re-read its status after its re-publish: %w", t.ID, err)
	}
	return !claimwork.RestackBlocked(now), nil
}

// approvedHead reports whether task id is approved but not published (wasPublished is
// false) and, if so, the head the fixer starts from, so that settleApproval can tell
// whether the fixer changed the approved code.
func (k *keeper) approvedHead(ctx context.Context, id string, wasPublished bool) (head string, approved bool, err error) {
	if wasPublished {
		return "", false, nil
	}
	t, err := k.Store.GetTask(ctx, id)
	if err != nil {
		return "", false, fmt.Errorf("%s: load it to check its approval before the fixer: %w", id, err)
	}
	if !t.Approved {
		return "", false, nil
	}
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return "", false, fmt.Errorf("%s: load its branch to record the approved head before the fixer: %w", id, err)
	}
	if br.HeadSHA == "" {
		return "", false, fmt.Errorf("%s is approved but its branch %s has no recorded head; restore the branch and run keep again", id, br.Name)
	}
	return br.HeadSHA, true, nil
}

// settleApproval keeps the approval of the approved task id, fixed from head before to head
// after, when the fixer left its tree as it was: the approved code is unchanged, so it stays
// in the publish queue. A fixer that changed files clears the approval and lists the task
// under NeedsApproval.
func (k *keeper) settleApproval(ctx context.Context, id, before, after string) error {
	treeBefore, err := gitx.TreeOf(ctx, k.Paths.Root, before)
	if err != nil {
		return fmt.Errorf("%s: read the tree of its head %s before the fixer to decide on its approval: %w", id, strx.Short(before), err)
	}
	treeAfter, err := gitx.TreeOf(ctx, k.Paths.Root, after)
	if err != nil {
		return fmt.Errorf("%s: read the tree of its head %s after the fixer to decide on its approval: %w", id, strx.Short(after), err)
	}
	if treeBefore == treeAfter {
		n, err := k.Store.MaxAttemptN(ctx, id)
		if err != nil {
			return fmt.Errorf("%s: read its latest attempt to keep its approval: %w", id, err)
		}
		if err := k.Store.KeepApproval(ctx, id, n, "keeper: the fixer changed no file and the gate passed on its re-run"); err != nil {
			return fmt.Errorf("%s: %w; approve it again with `mill review approve %s`", id, err, id)
		}
		k.claims().Logf("%s: the fixer changed no file; the approval stands", id)
		return nil
	}
	files, err := gitx.ChangedPaths(ctx, k.Paths.Root, before, after)
	if err != nil {
		return fmt.Errorf("%s: count the files the fixer changed between %s and %s: %w", id, strx.Short(before), strx.Short(after), err)
	}
	reason := fmt.Sprintf("keeper: the fixer changed %d file(s) after the approval; review it again", len(files))
	if err := k.Store.ClearApproval(ctx, id, reason); err != nil {
		return fmt.Errorf("%s: %w", id, err)
	}
	k.res.NeedsApproval = append(k.res.NeedsApproval, id)
	k.claims().Logf("%s: the fixer changed %d file(s); approve it again with `mill review approve %s`", id, len(files), id)
	return nil
}

// staleParent reports whether the restacked task t (now at head) sits on a parent head that
// moved since its restack (a parent fixed after its gate went red, or itself stale). Such a
// task is neither gated nor published: its step is marked stale and another reconcile pass
// restacks it (executor.Again).
func (k *keeper) staleParent(ctx context.Context, t store.Task, head string) (bool, error) {
	if k.step == nil {
		return false, nil
	}
	parent := k.step.StaleParent()
	for _, id := range k.step.ParentIDs() {
		if parent != "" {
			break
		}
		pb, err := k.Store.GetBranch(ctx, id)
		if err != nil {
			return false, fmt.Errorf("parent %s of %s has no branch: %w", id, t.ID, err)
		}
		if pb.HeadSHA == "" {
			continue
		}
		in, err := gitx.IsAncestor(ctx, k.Paths.Root, pb.HeadSHA, head)
		if err != nil {
			return false, fmt.Errorf("compare %s with its parent %s: %w", t.ID, id, err)
		}
		if !in {
			parent = id
		}
	}
	if parent == "" {
		// A parent that landed during the move: the task is still based on its branch, which a
		// re-publish refuses; restacked again, it moves onto the base branch.
		var err error
		if parent, err = k.landedBase(ctx, t.ID); err != nil {
			return false, err
		}
	}
	if parent == "" {
		return false, nil
	}
	k.step.MarkStale()
	k.claims().Logf("%s: its parent %s moved after this restack; not gated or published, restacking it again", t.ID, parent)
	return true, nil
}

// unlessParentPending wraps the sync's QueueGate: a task whose parent is about to change (see
// parentPending) is not queued onto it but left for its parent's work to finish, which
// restacks it again. nil stays nil (the sync gates inline).
func (k *keeper) unlessParentPending(queue func(ctx context.Context, t store.Task, br store.Branch) error) func(ctx context.Context, t store.Task, br store.Branch) error {
	if queue == nil {
		return nil
	}
	return func(ctx context.Context, t store.Task, br store.Branch) error {
		parent, why, err := k.parentPending(ctx, t.ID, false)
		if err != nil {
			return err
		}
		if parent != "" {
			k.claims().Logf("%s: not gated yet: its parent %s %s; left for its parent's work to finish", t.ID, parent, why)
			return nil
		}
		return queue(ctx, t, br)
	}
}

// landedBase returns the landed dependency of task id whose branch is still id's recorded
// base, "" when none is.
func (k *keeper) landedBase(ctx context.Context, id string) (string, error) {
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return "", fmt.Errorf("load the branch of %s to check its base: %w", id, err)
	}
	deps, err := k.Store.TaskDeps(ctx, id)
	if err != nil {
		return "", fmt.Errorf("read the dependencies of %s: %w", id, err)
	}
	for _, d := range deps {
		dt, err := k.Store.GetTask(ctx, d)
		if err != nil {
			return "", fmt.Errorf("load %s, a dependency of %s: %w", d, id, err)
		}
		if dt.Status != store.TaskLanded {
			continue
		}
		db, err := k.Store.GetBranch(ctx, d)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("load the branch of %s, a dependency of %s: %w", d, id, err)
		}
		if db.Name != "" && db.Name == br.Base {
			return d, nil
		}
	}
	return "", nil
}

// parentPending returns a dependency of the restacked task id that is about to change, and
// why: one with keeper work queued or running (a queued move or gate), or a published one not
// re-published at its recorded head. With wait, the parents in the task's stack are waited for
// first (a parent whose gate failed is not pending: the caller blocks the task for it); without,
// they are left to the stack, which orders the task's gate and publish after theirs. "" when
// none is.
func (k *keeper) parentPending(ctx context.Context, id string, wait bool) (parent, why string, err error) {
	inStack := map[string]bool{}
	if k.step != nil && wait {
		failed, err := k.step.WaitParents(ctx)
		if err != nil || failed != "" {
			return "", "", err
		}
	} else if k.step != nil {
		for _, p := range k.step.ParentIDs() {
			inStack[p] = true
		}
	}
	if parent, err := k.parentWithWork(ctx, id); err != nil || (parent != "" && !inStack[parent]) {
		return parent, "has keeper work queued or running", err
	}
	deps, err := k.Store.TaskDeps(ctx, id)
	if err != nil {
		return "", "", fmt.Errorf("read the dependencies of %s to check that they are re-published: %w", id, err)
	}
	for _, d := range deps {
		if inStack[d] {
			continue
		}
		dt, err := k.Store.GetTask(ctx, d)
		if err != nil {
			return "", "", fmt.Errorf("load %s, a dependency of %s: %w", d, id, err)
		}
		if !store.IsPublished(dt.Status) {
			continue
		}
		db, err := k.Store.GetBranch(ctx, d)
		if err != nil {
			return "", "", fmt.Errorf("load the branch of %s, a dependency of %s: %w", d, id, err)
		}
		if db.PublishedSHA == "" || db.HeadSHA == "" {
			continue
		}
		pubTree, err := gitx.TreeOf(ctx, k.Paths.Root, db.PublishedSHA)
		if err != nil {
			return "", "", fmt.Errorf("read the published tree of %s, a dependency of %s: %w", d, id, err)
		}
		headTree, err := gitx.TreeOf(ctx, k.Paths.Root, db.HeadSHA)
		if err != nil {
			return "", "", fmt.Errorf("read the head tree of %s, a dependency of %s: %w", d, id, err)
		}
		if pubTree != headTree {
			return d, fmt.Sprintf("is not re-published at its head %s yet", strx.Short(db.HeadSHA)), nil
		}
	}
	return "", "", nil
}

// republish pushes a changed published task again (syncer.RestackOps.Republish).
func (k *keeper) republish(ctx context.Context, id string) error {
	return k.republishWith(ctx, id, false)
}

// republishWith re-publishes task id; skipGate publishes a head the gate did not pass at
// without running it (publish.Options.SkipGate), for CI to check.
func (k *keeper) republishWith(ctx context.Context, id string, skipGate bool) error {
	t, err := k.Store.GetTask(ctx, id)
	if err != nil {
		return fmt.Errorf("load %s to re-publish it: %w", id, err)
	}
	// Its review may have merged since the pass's sync: it is landed, not gated and re-published.
	// A re-publish that skips the gate runs no gate and is left alone.
	if store.IsPublished(t.Status) && !skipGate {
		landed, err := k.landedMeanwhile(ctx, id, "re-gating and re-publishing it")
		if err != nil {
			return err
		}
		if landed {
			if k.step != nil {
				k.step.MarkStale()
			}
			return nil
		}
	}
	var serialize func(func())
	if k.step != nil {
		serialize = k.step.Serialize
	}
	w := k.claims()
	return k.ops().Republish(ctx, t, syncer.Republishing{Activity: "publish", SkipGate: skipGate, Serialize: serialize,
		Failed: "re-publishing failed",
		Log: func(rp syncer.Republished) {
			w.Logf("%s: republished %s at %s", rp.TaskID, rp.Ref, strx.Short(rp.SHA))
		},
		OnConflict: k.republishConflict})
}

// republishConflict moves the published task t, whose re-publish was refused for a conflict,
// onto its current target with the keeper's restack (restackFanIn for a fan-in task, else
// rebase onto its parent or the base tip): rerere, then the resolver, then a block for the
// operator (KP6). moved is always false once the restack has run: the restack path re-publishes
// the task itself (settle, gateAndPublish), defers that to its pipelined step, the queued work
// or a pending parent, or blocks the task or makes it wait, and that state is left as it is.
// Publishing again here would push twice, or push a head before its deferred gate and verifier.
func (k *keeper) republishConflict(ctx context.Context, t store.Task) (moved bool, err error) {
	br, err := k.Store.GetBranch(ctx, t.ID)
	if err != nil {
		return false, fmt.Errorf("task %s is published but its branch cannot be loaded to restack it: %w", t.ID, err)
	}
	deps, err := k.Store.TaskDeps(ctx, t.ID)
	if err != nil {
		return false, fmt.Errorf("read the dependencies of %s to find its restack target: %w", t.ID, err)
	}
	if len(deps) > 1 {
		err = k.restackFanIn(ctx, t, br)
	} else {
		c, cerr := k.ciRestackTarget(ctx, t.ID)
		if cerr != nil {
			return false, cerr
		}
		if c.wait {
			k.skip(t.ID, "its parent is not ready to restack onto yet")
			return false, nil
		}
		k.claims().Logf("%s: re-publish conflicts; rebasing onto %s (%s)", t.ID, c.onto, strx.Short(c.tip))
		err = k.rebase(ctx, t, br, c.onto, c.tip, c.landed)
	}
	return false, err
}

// stepper reports the current step of a pass to Options.Step, once per change. The zero
// value and a nil fn report nothing.
type stepper struct {
	fn         func(step, waitsOn string)
	mu         sync.Mutex
	step, wait string
}

// set reports step and what it waits on when either differs from the last report.
func (s *stepper) set(step, waitsOn string) {
	if s == nil || s.fn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.step == step && s.wait == waitsOn {
		return
	}
	s.step, s.wait = step, waitsOn
	s.fn(step, waitsOn)
}

// finish reports the end of the pass: an empty step, even when none was reported before.
func (s *stepper) finish() {
	if s == nil || s.fn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.step, s.wait = "", ""
	s.fn("", "")
}

// waitingOnLoad reports whether the last report says the step waits on the load.
func (s *stepper) waitingOnLoad() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.HasPrefix(s.wait, "load (")
}

// loadReporter reports a load above the limit as what step waits on, each time the reading
// changes, and clears it when the load is at or under the limit.
type loadReporter struct {
	sysload.Probe
	s    *stepper
	step string
	max  func() float64 // the limit now; 0 means no wait
}

func (p *loadReporter) Load1() (float64, error) {
	l, err := p.Probe.Load1()
	if err != nil {
		return l, err
	}
	if m := p.max(); m > 0 && l > m {
		p.s.set(p.step, fmt.Sprintf("load (%.1f > gate_max_load %g)", l, m))
	} else if p.s.waitingOnLoad() {
		p.s.set(p.step, "")
	}
	return l, nil
}

// loadProbe wraps the load probe of a gate of step (nil means the system's) so that its
// readings report what the step waits on. Without Options.Step it returns probe unchanged.
func (s *stepper) loadProbe(step string, probe sysload.Probe, cfg config.Config) sysload.Probe {
	if s == nil || s.fn == nil {
		return probe
	}
	if probe == nil {
		probe = publish.LoadWaitSystem()
	}
	return &loadReporter{Probe: probe, s: s, step: step, max: func() float64 {
		if cfg.GateLoadWait.Duration <= 0 {
			return 0
		}
		return cfg.MaxLoad(probe.CPUs())
	}}
}
