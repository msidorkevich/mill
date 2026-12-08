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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/mergewatch"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/restack"
	"github.com/msidorkevich/mill/internal/store"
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
	Store    *store.Store
	Cfg      config.Config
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
	// store.NewClaimer("keep").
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
}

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
}

type keeper struct {
	Options
	upstream string // <remote>/<base_branch>
	res      *Result
	step     *syncer.Step[*Result] // the task being restacked in a pipelined goal; nil runs inline
	recheck  *mergeRecheck         // shared by every keeper of the pass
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
	fetch := k.Fetch
	if fetch == nil {
		fetch = gitx.Fetch
	}
	if err := fetch(ctx, k.Paths.Root, k.Cfg.Remote); err != nil {
		return fmt.Errorf("fetch %s to check whether %s merged before %s: %w; check the remote and run keep again", k.Cfg.Remote, id, action, err)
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
	landed, method, err := syncer.LandIfMerged(ctx, syncer.Options{Store: k.Store, Cfg: k.Cfg, Paths: k.Paths, Host: k.Host, Out: k.Out,
		Stderr: k.Stderr, Now: k.Now, Claimer: k.Claimer}, id)
	if err != nil {
		return false, fmt.Errorf("check whether %s merged before %s: %w", id, action, err)
	}
	if !landed {
		return false, nil
	}
	_, err = k.recordLanded(ctx, id, method)
	return true, err
}

// recordLanded adds task id, which landed by method, to Result.Sync.Landed with the commit
// its task-landed event names, and returns that entry.
func (k *keeper) recordLanded(ctx context.Context, id, method string) (syncer.Landed, error) {
	l := syncer.Landed{TaskID: id, Method: method}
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
		k.claims().Logf("%s: landed in %s (%s)", l.TaskID, claimwork.Short(rl.Commit), l.Method)
	}
	if err != nil {
		return fmt.Errorf("check for merged reviews before retrying failed publish hooks: %w", err)
	}
	return nil
}

// claims are the helpers shared with sync, reporting into the pass's current result.
func (k *keeper) claims() *claimwork.Worker {
	w := &claimwork.Worker{Store: k.Store, Claimer: k.Claimer, Out: k.Out,
		Cfg: k.Cfg, Paths: k.Paths, Host: k.Host, MaxParallelGates: k.MaxParallelGates, GateSlotPoll: k.GateSlotPoll,
		LandParent: syncer.LandParent(syncer.Options{Store: k.Store, Cfg: k.Cfg, Paths: k.Paths, Host: k.Host, Out: k.Out,
			Stderr: k.Stderr, Now: k.Now, Claimer: k.Claimer}),
		Who: "keeper", Verb: "rebased",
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

// Pass runs one reconcile pass. Problems with one task block that task and are reported in
// the result; an error means the pass itself could not continue.
func Pass(ctx context.Context, o Options) (Result, error) {
	res := Result{Rebased: []Rebased{}, ResolvedRerere: []string{}, ResolvedAgent: []string{}, Fixed: []string{}, NeedsApproval: []string{},
		Blocked: []Blocked{}, Republished: []syncer.Republished{}, NeedsRepublish: []syncer.NeedsRepublish{}, Skipped: []Skipped{},
		Queue: Queue{Published: []QueuePublished{}, Waiting: []QueueWaiting{}}, Busy: []syncer.Busy{}, CI: []cistatus.Change{},
		HookRetries: []HookRetry{}}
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
	sr, err := syncer.Sync(ctx, syncer.Options{Store: o.Store, Cfg: o.Cfg, Paths: o.Paths, Host: o.Host, Out: o.Out, Stderr: o.Stderr, Now: o.Now, SkipCIStatus: true,
		ReportRedGate: true, LeaveFanIn: true, Claimer: o.Claimer, MaxParallelGates: o.MaxParallelGates, GateSlotPoll: o.GateSlotPoll,
		Pipeline: o.Pipeline, ResolveOrigin: store.OriginKeepResolve})
	res.Sync = sr
	if err != nil {
		return res, err
	}
	k := &keeper{Options: o, upstream: o.Cfg.Remote + "/" + o.Cfg.BaseBranch, res: &res, recheck: recheck}

	// KP7 for the branches sync restacked: their gate is red, so the fixer runs.
	for _, gr := range sr.GateRed {
		t, err := k.Store.GetTask(ctx, gr.TaskID)
		if err != nil {
			return res, err
		}
		// The sync detected merges before its restacks and gates: a task merged meanwhile is
		// landed, not fixed and re-published.
		if landed, err := k.landedMeanwhile(ctx, t.ID, "running the fixer"); err != nil {
			return res, err
		} else if landed {
			continue
		}
		if err := k.withClaim(ctx, t.ID, t.Status, func() error {
			_, err := k.fix(ctx, t, gr.Gate, t.Status == store.TaskPublished)
			return err
		}); err != nil {
			return res, err
		}
	}

	var goals []store.Goal
	if o.Goal != "" {
		g, err := o.Store.GetGoal(ctx, o.Goal)
		if err != nil {
			return res, fmt.Errorf("goal %s: %w", o.Goal, err)
		}
		goals = []store.Goal{g}
	} else if goals, err = o.Store.ListGoals(ctx); err != nil {
		return res, err
	}
	for _, g := range goals {
		if err := k.goal(ctx, g); err != nil {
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
	// A publish hook that failed and opened no PR runs again, at most once per pass and
	// backing off while it keeps failing the same way.
	if err := k.hookRetryFailed(ctx); err != nil {
		return res, err
	}
	// Last, so that restacked and re-published tasks are queried at their new head.
	changes, err := cistatus.Poll(ctx, cistatus.Options{Store: o.Store, Cfg: o.Cfg, Root: o.Paths.Root, Goal: o.Goal, Out: o.Out, Stderr: o.Stderr, Now: o.Now})
	res.CI = append(res.CI, changes...)
	if err != nil {
		return res, err
	}
	if err := k.fixCI(ctx); err != nil {
		return res, err
	}
	return res, nil
}

// goal walks a goal's tasks parents first.
func (k *keeper) goal(ctx context.Context, g store.Goal) error {
	tasks, err := k.Store.GoalTasks(ctx, g.ID)
	if err != nil {
		return err
	}
	if len(tasks) == 0 {
		return nil
	}
	known := map[string]bool{}
	for _, t := range tasks {
		known[t.ID] = true
	}
	var pl plan.Plan
	if err := json.Unmarshal(g.Plan, &pl); err != nil {
		return fmt.Errorf("goal %s has an unreadable plan: %w", g.ID, err)
	}
	locals, err := pl.Order()
	if err != nil {
		return fmt.Errorf("goal %s plan: %w", g.ID, err)
	}
	// Each task is restacked in order; its gate and publish run in the background while the
	// next one is restacked. Results and progress are handed back in stack order. The
	// pipeline's progress lines for a task (resolver, verifier, fixer) go with the task's.
	var rt *stepRouter
	if k.Pipeline.Out != nil {
		rt = &stepRouter{out: k.Pipeline.Out, steps: map[string]io.Writer{}}
		k.Pipeline.Out = rt
		defer func() { k.Pipeline.Out = rt.out }()
	}
	emit := func(p *syncer.Step[*Result]) {
		k.res.add(p.Res)
		if k.Out != nil && p.Out.Len() > 0 {
			k.Out.Write(p.Out.Bytes())
		}
	}
	// A child restacked onto its parent's head while the parent's gate went red and the fixer
	// moved it is stale: another round restacks it onto the fixed head. Each round needs a
	// fix, so the rounds are bounded by the tasks.
	for round := 0; ; round++ {
		st := syncer.NewStack[*Result]()
		if rt != nil {
			rt.reset()
		}
		err := k.goalSteps(ctx, g, locals, known, st, rt, emit)
		if err = errors.Join(err, st.Drain(true, emit)); err != nil {
			return err
		}
		stale := st.Stale()
		if len(stale) == 0 {
			return nil
		}
		if round >= len(locals) {
			for _, id := range stale {
				k.skip(id, "its parent's head kept moving during this pass; the next pass restacks it")
			}
			return nil
		}
	}
}

// stepRouter sends the pipeline's progress lines of a task restacked in a pipelined goal to the
// task's step, so that they come out in stack order; other lines go to out. The pipeline writes
// whole lines that start with the task ID.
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

func (r *stepRouter) Write(b []byte) (int, error) {
	id, _, _ := strings.Cut(string(b), " ")
	id = strings.TrimSuffix(id, ":")
	r.mu.Lock()
	w := r.steps[id]
	r.mu.Unlock()
	if w == nil {
		w = r.out
	}
	return w.Write(b)
}

// goalSteps restacks the goal's tasks in plan order, one step of st each.
func (k *keeper) goalSteps(ctx context.Context, g store.Goal, locals []string, known map[string]bool, st *syncer.Stack[*Result], rt *stepRouter, emit func(*syncer.Step[*Result])) error {
	for _, l := range locals {
		if err := st.Drain(false, emit); err != nil {
			return err
		}
		id := store.TaskID(g.ID, l)
		if !known[id] {
			continue
		}
		// Reload: an earlier step may have changed it.
		t, err := k.Store.GetTask(ctx, id)
		if err != nil {
			return err
		}
		// A task blocked by a restack is retried: the resolver may get it through.
		if t.Status != store.TaskVerified && t.Status != store.TaskPublished && !claimwork.RestackBlocked(t) {
			continue
		}
		deps, err := k.Store.TaskDeps(ctx, id)
		if err != nil {
			return err
		}
		if claimwork.RestackBlocked(t) && len(deps) <= 1 && k.syncBlocked(id) {
			// The sync of this pass already tried it with the resolver: once per pass.
			continue
		}
		br, err := k.Store.GetBranch(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", id, t.Status, err)
		}
		if br.Name == "" {
			continue
		}
		p := st.Add(id, deps, &Result{})
		tk := &keeper{Options: k.Options, upstream: k.upstream, res: p.Res, step: p, recheck: k.recheck}
		tk.Out = &p.Out
		if rt != nil {
			rt.add(id, &p.Out)
		}
		err = tk.skipGone(id, tk.task(ctx, t, br))
		p.Finish()
		if err != nil {
			return err
		}
	}
	return nil
}

// syncBlocked reports whether the sync of this pass blocked task id.
func (k *keeper) syncBlocked(id string) bool {
	for _, b := range k.res.Sync.Blocked {
		if b.TaskID == id {
			return true
		}
	}
	return false
}

// task works out the base tip of one task and rebases it when it would conflict with it. A
// task blocked by a restack is restacked again whether or not it conflicts.
func (k *keeper) task(ctx context.Context, t store.Task, br store.Branch) error {
	deps, err := k.Store.TaskDeps(ctx, t.ID)
	if err != nil {
		return err
	}
	if len(deps) > 1 {
		return k.restackFanIn(ctx, t, br)
	}
	onto, landed, stacked := k.upstream, false, false
	var tip string
	if len(deps) == 1 {
		dep := deps[0]
		dt, err := k.Store.GetTask(ctx, dep)
		if err != nil {
			return err
		}
		db, err := k.Store.GetBranch(ctx, dep)
		if err != nil {
			return fmt.Errorf("dependency %s of %s has no branch: %w", dep, t.ID, err)
		}
		switch {
		case dt.Status == store.TaskLanded:
			if t.Status == store.TaskPublished || t.RestackBlockedFrom == store.TaskPublished {
				_, parentRef, ok, err := syncer.MergedIntoLandedParent(ctx, k.Store, k.Paths.Root, k.Cfg.Remote, t, br)
				if err != nil {
					return fmt.Errorf("check where the review of %s was merged: %w", t.ID, err)
				}
				if ok {
					// Its review sits on a branch that already landed: rebasing and pushing it
					// would publish changes the review already carried. Wait for a human.
					return k.withClaim(ctx, t.ID, t.Status, func() error {
						return k.claims().Block(ctx, t.ID, syncer.MergedIntoLandedParentReason(t.ID, parentRef, k.Cfg.BaseBranch))
					})
				}
			}
			landed = br.Base == db.Name
		case store.Done(dt.Status) && db.HeadSHA != "":
			onto, tip, stacked = db.Name, db.HeadSHA, true
		default:
			k.skip(t.ID, fmt.Sprintf("dependency %s is %s; waiting for it", dep, dt.Status))
			return nil
		}
	}
	if tip == "" {
		if tip, err = gitx.RevParse(ctx, k.Paths.Root, "refs/remotes/"+k.upstream); err != nil {
			return fmt.Errorf("remote %s has no branch %s: %w", k.Cfg.Remote, k.Cfg.BaseBranch, err)
		}
	}
	if br.HeadSHA == "" {
		k.skip(t.ID, "no recorded head commit")
		return nil
	}

	// KP4/KP5: a branch that still merges cleanly is left alone.
	root := k.Paths.Root
	in, err := gitx.IsAncestor(ctx, root, tip, br.HeadSHA)
	if err != nil {
		return fmt.Errorf("compare %s with %s: %w", t.ID, onto, err)
	}
	blocked := claimwork.RestackBlocked(t)
	if in && !blocked {
		return nil
	}
	var files []string
	if !in {
		if files, err = gitx.MergeConflicts(ctx, root, tip, br.HeadSHA); err != nil {
			return fmt.Errorf("conflict check of %s against %s: %w", t.ID, onto, err)
		}
	}
	if len(files) == 0 {
		if !stacked && !blocked {
			return nil
		}
		if landed, err := k.landedMeanwhile(ctx, t.ID, "rebasing it"); err != nil || landed {
			return err
		}
		// A branch stacked on a parent whose head moved (restacked or fixed earlier in this
		// pass) is restacked even without a conflict: published from a branch that lacks the
		// parent's head, it would be stacked on a stale parent.
		return k.withClaim(ctx, t.ID, t.Status, func() error {
			if blocked {
				k.claims().Logf("%s: blocked by a restack; restacking onto %s (%s) again", t.ID, onto, claimwork.Short(tip))
			} else {
				k.claims().Logf("%s: does not hold the head of %s (%s); rebasing", t.ID, onto, claimwork.Short(tip))
			}
			return k.rebase(ctx, t, br, onto, tip, landed)
		})
	}
	// The resolver and the re-publish must not run for a task merged since the sync.
	if landed, err := k.landedMeanwhile(ctx, t.ID, "rebasing it"); err != nil || landed {
		return err
	}
	return k.withClaim(ctx, t.ID, t.Status, func() error {
		k.claims().Logf("%s: conflicts with %s (%s) in %s; rebasing", t.ID, onto, claimwork.Short(tip), strings.Join(files, ", "))
		return k.rebase(ctx, t, br, onto, tip, landed)
	})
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

// resolve asks the resolver agent to resolve the conflicted files in wt and checks no
// conflict markers are left. The returned step and detail say what failed.
func (k *keeper) resolve(ctx context.Context, t store.Task, wt, onto string, baseCommits []prompt.BaseCommit, files []string) (step string, marked []string, detail string) {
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
	ro := restack.Options{Pipeline: k.Pipeline, Store: k.Store, Cfg: k.Cfg, Claims: k.claims(), Origin: store.OriginKeepResolve, Verify: false}
	res, err := restack.Move(ctx, ro, t, br, restack.Target{Onto: onto, OntoSHA: tip, Landed: landed})
	if err != nil {
		return k.moveFailed(ctx, t, br, onto, tip, err)
	}
	if res.Blocked {
		return nil // the engine blocked the task and said why
	}
	if res.UpToDate {
		if !claimwork.RestackBlocked(t) {
			return nil
		}
		// The branch already contains tip: record it as the task's base and give the task its
		// status back.
		if landed {
			br.Base = k.Cfg.BaseBranch
		}
		br.BaseSHA = tip
		if err := k.Store.SaveBranch(ctx, br); err != nil {
			return fmt.Errorf("%s already contains %s (%s) but recording it as its base failed: %w", t.ID, onto, claimwork.Short(tip), err)
		}
		return k.unblock(ctx, t)
	}
	old := res.Old
	return k.settle(ctx, t, old, res.New, restacked{onto: onto, tip: tip, oldStart: res.OldStart, agent: res.Agent, rerere: res.Rerere, recorded: true},
		func(step string, files []string, detail string) error {
			return k.undo(ctx, t, old, false, "rebasing onto "+onto, tip, step, files, detail)
		})
}

// retryAdvice ends the reason a failed restack blocks a task with.
const retryAdvice = "run `mill keep` or `mill run --retry-blocked` to try again"

// undo puts the branch back at old and blocks t because step of what (a move onto tip)
// failed. A block during the restack itself (restack) is retried by later syncs and keeps; a
// failed check of a finished restack waits for `mill run --retry-blocked`.
func (k *keeper) undo(ctx context.Context, t store.Task, old store.Branch, restack bool, what, tip, step string, files []string, detail string) error {
	// A task that landed meanwhile is neither put back nor blocked.
	if err := k.claims().Gone(ctx, t.ID); err != nil {
		return err
	}
	if err := k.restore(ctx, old); err != nil {
		return fmt.Errorf("%s: %s failed (%s: %s) and the branch could not be restored: %w", t.ID, what, step, detail, err)
	}
	where := ""
	if len(files) > 0 {
		where = " in " + strings.Join(files, ", ")
	}
	reason := fmt.Sprintf("keeper: %s (%s) failed at %s%s: %s; the branch is unchanged; %s",
		what, claimwork.Short(tip), step, where, detail, retryAdvice)
	if restack {
		return k.claims().BlockRestack(ctx, t, reason)
	}
	return k.claims().Block(ctx, t.ID, reason)
}

// moveFailed handles a restack.Move of t that returned err (for example, the resolver agent
// could not run). When the branch is verifiably back at its old head, the task is blocked with
// err as the reason, so the rest of the pass goes on; otherwise err is returned.
func (k *keeper) moveFailed(ctx context.Context, t store.Task, br store.Branch, onto, tip string, err error) error {
	if gerr := k.claims().Gone(ctx, t.ID); gerr != nil {
		return gerr
	}
	if ctx.Err() != nil || !unchanged(ctx, br) {
		return err
	}
	return k.claims().BlockRestack(ctx, t, fmt.Sprintf("keeper: moving onto %s (%s) failed: %v; the branch is unchanged; %s",
		onto, claimwork.Short(tip), err, retryAdvice))
}

// unchanged reports whether br's worktree is clean on br.Name at br.HeadSHA, with no rebase
// in progress (a rebase detaches HEAD from the branch).
func unchanged(ctx context.Context, br store.Branch) bool {
	if br.Worktree == "" || br.Name == "" || br.HeadSHA == "" {
		return false
	}
	head, err := gitx.Run(ctx, br.Worktree, "symbolic-ref", "-q", "--short", "HEAD")
	if err != nil || strings.TrimSpace(head) != br.Name {
		return false
	}
	sha, err := gitx.RevParse(ctx, br.Worktree, "HEAD")
	if err != nil || sha != br.HeadSHA {
		return false
	}
	dirty, err := gitx.HasChanges(ctx, br.Worktree)
	return err == nil && !dirty
}

// restoreStatus gives t, blocked by a restack, back the status it had before; it returns t as it
// is now. Any other task is returned as it is.
func (k *keeper) restoreStatus(ctx context.Context, t store.Task) (store.Task, error) {
	if !claimwork.RestackBlocked(t) {
		return t, nil
	}
	from := t.RestackBlockedFrom
	if err := k.Store.SetTaskStatus(ctx, t.ID, from, "", ""); err != nil {
		return t, fmt.Errorf("%s was restacked but restoring its status %s failed: %w", t.ID, from, err)
	}
	t.Status, t.Reason, t.RestackBlockedFrom = from, "", ""
	k.claims().Logf("%s: restack succeeded; %s again", t.ID, from)
	return t, nil
}

// unblock gives t, blocked by a restack and already on its base, back the status it had; a
// published task is re-published (its gate re-run first when it did not pass at the head).
func (k *keeper) unblock(ctx context.Context, t store.Task) error {
	t, err := k.restoreStatus(ctx, t)
	if err != nil || t.Status != store.TaskPublished {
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

	if err := k.Store.SaveBranch(ctx, br); err != nil {
		return fail("recording the new head", nil, err.Error())
	}
	// A task blocked by an earlier restack gets back the status it had.
	t, err := k.restoreStatus(ctx, t)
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

// failedParent waits for the parents restacked in the same goal and returns the first whose
// gate failed, "" when none did (or the task is not pipelined).
func (k *keeper) failedParent(ctx context.Context) (string, error) {
	if k.step == nil {
		return "", nil
	}
	return k.step.WaitParents(ctx)
}

// parentFailedReason is why a restacked task was neither gated nor published.
func parentFailedReason(onto, parent string) string {
	return fmt.Sprintf("keeper: not gated or re-published after rebasing onto %s because the gate of its parent %s failed; every sync retries it once %s is green again",
		onto, parent, parent)
}

// gateAndPublish checks the restacked branch br (formerly old), with gctx for its gate
// (cancelled when a parent's gate fails), and re-publishes a published task. ok reports
// whether it ended green, so that its children may be published. A task whose parent's gate
// failed is neither gated nor published.
func (k *keeper) gateAndPublish(ctx, gctx context.Context, t store.Task, old, br store.Branch, r restacked, by string, fail func(step string, files []string, detail string) error) (bool, error) {
	newHead := br.HeadSHA
	wasPublished := t.Status == store.TaskPublished
	// Another step of the pass may have landed it since it was restacked.
	if err := k.claims().Gone(ctx, t.ID); err != nil {
		return false, err
	}
	po, actErr := k.gateOptions(ctx, t.ID)
	if r.agent {
		// The agent changed code: the gate and the verifier both check it.
		if err := k.claims().Activity(ctx, t.ID, "waiting for gate"); err != nil {
			return false, err
		}
		g, err := k.gateAtHead(ctx, gctx, po, t, br)
		if *actErr != nil {
			return false, *actErr
		}
		if parent, perr := k.failedParent(ctx); perr != nil || parent != "" {
			if perr != nil {
				return false, errors.Join(perr, err)
			}
			return false, fail("the gate", nil, parentFailedReason(r.onto, parent))
		}
		if stale, err := k.staleParent(ctx, t, newHead); err != nil || stale {
			return false, err
		}
		if err != nil {
			return false, fail("the gate", nil, err.Error())
		}
		if !g.Passed {
			return false, fail("the gate", nil, "it failed after the resolution:\n"+publish.FailedCommands(g))
		}
		if err := k.claims().Activity(ctx, t.ID, "verify"); err != nil {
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
			return false, fail("the verifier", nil, fmt.Sprintf("verdict %s: %s", v.Verdict, oneLine(v.Summary)))
		}
		br.GateSHA = newHead
		if err := k.Store.SaveBranch(ctx, br); err != nil {
			return false, fail("recording the new head", nil, err.Error())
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
	k.claims().Logf("%s: rebased onto %s (%s), head %s -> %s (resolved by %s)", t.ID, r.onto, claimwork.Short(r.tip), claimwork.Short(old.HeadSHA), claimwork.Short(newHead), by)

	if !r.agent && wasPublished && k.Cfg.RestackGateCI() {
		// restack_gate = "ci": the review's CI checks the re-published head instead.
		return k.deferGateToCI(ctx, t, br, r, po)
	}
	if !r.agent {
		// KP3: after a rebase without the agent the gate is re-run, the verifier is not.
		if err := k.claims().Activity(ctx, t.ID, "waiting for gate"); err != nil {
			return false, err
		}
		g, err := k.gateAtHead(ctx, gctx, po, t, br)
		if *actErr != nil {
			return false, *actErr
		}
		if parent, perr := k.failedParent(ctx); perr != nil || parent != "" {
			if perr != nil {
				return false, errors.Join(perr, err)
			}
			return false, k.claims().BlockRestack(ctx, t, parentFailedReason(r.onto, parent))
		}
		if stale, serr := k.staleParent(ctx, t, newHead); serr != nil || stale {
			return false, serr
		}
		if err != nil {
			return false, k.claims().Block(ctx, t.ID, fmt.Sprintf("keeper: the gate could not be re-run after the rebase: %v", err))
		}
		if !g.Passed {
			// A fixed task is green again (at a new head, which its stale children are
			// restacked onto in another round).
			return k.fix(ctx, t, g, wasPublished)
		}
		br.GateSHA = newHead
		if err := k.Store.SaveBranch(ctx, br); err != nil {
			return false, fmt.Errorf("record the gate result of %s at %s: %w", t.ID, claimwork.Short(newHead), err)
		}
	}
	if !wasPublished {
		return true, nil
	}
	return true, k.republish(ctx, t.ID)
}

// GateDeferredToCIEvent records that a restacked published task was re-published without a
// local gate run: the review's CI checks its new head (restack_gate = "ci").
const GateDeferredToCIEvent = "gate-deferred-to-ci"

// deferGateToCI re-publishes the published task t, restacked without the resolver to br's
// head, without running the gate locally: the status hook reads the review's CI at the new
// head, and a failure there goes to the fixer when ci_fix is on (fixCI). A gate that already
// passed on the same tree is reused first; gate_sha is set only then.
func (k *keeper) deferGateToCI(ctx context.Context, t store.Task, br store.Branch, r restacked, po publish.Options) (bool, error) {
	newHead := br.HeadSHA
	g, reused, err := k.reusedGateAtHead(ctx, po, t, br)
	if parent, perr := k.failedParent(ctx); perr != nil || parent != "" {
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
		if err := k.Store.SaveBranch(ctx, br); err != nil {
			return false, fmt.Errorf("record the gate result of %s at %s: %w", t.ID, claimwork.Short(newHead), err)
		}
		return true, k.republish(ctx, t.ID)
	}
	goalID, _ := store.SplitTaskID(t.ID)
	if _, err := k.Store.AppendEvent(ctx, GateDeferredToCIEvent, goalID, t.ID, map[string]string{"head": newHead, "onto": r.onto, "onto_sha": r.tip}); err != nil {
		return false, fmt.Errorf("record that the gate of %s at %s is deferred to CI: %w", t.ID, claimwork.Short(newHead), err)
	}
	k.claims().Logf("%s: gate deferred to CI at %s (restack_gate = \"ci\")", t.ID, claimwork.Short(newHead))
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
	err := claimwork.LockWorktree(ctx, br.Worktree, br.Name, func(lctx context.Context) (err error) {
		rctx, cancel := context.WithCancel(lctx)
		defer cancel()
		stop := func() bool { return false }
		defer func() { stop() }()
		activity := po.GateActivity
		po.GateActivity = func(step string) error {
			if step == "waiting for gate" {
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
			return activity(step)
		}
		g, err = publish.GateAtHead(rctx, po, t, br, "keeper")
		if err == nil && gctx.Err() != nil {
			err = fmt.Errorf("gate re-run interrupted: %w", gctx.Err())
		}
		return err
	})
	return g, err
}

// restore puts the branch back at the old head: it aborts a rebase in progress, resets a
// finished one, restores the branch row and checks the worktree is clean at the old head. It
// holds the worktree throughout (re-entering a lock ctx already holds).
func (k *keeper) restore(ctx context.Context, old store.Branch) error {
	locked := false
	err := claimwork.LockWorktree(ctx, old.Worktree, old.Name, func(ctx context.Context) error {
		locked = true
		return k.restoreLocked(ctx, old)
	})
	if err != nil && !locked {
		return fmt.Errorf("restore %s: %w", old.Name, err)
	}
	return err
}

// restoreLocked is restore with ctx holding the worktree.
func (k *keeper) restoreLocked(ctx context.Context, old store.Branch) error {
	wt := old.Worktree
	in, err := rebaseInProgress(ctx, wt)
	if err != nil {
		return err
	}
	if in {
		if err := gitx.RebaseAbort(ctx, wt); err != nil {
			return err
		}
	}
	head, err := gitx.RevParse(ctx, wt, "HEAD")
	if err != nil {
		return fmt.Errorf("read the head of %s: %w", old.Name, err)
	}
	if head != old.HeadSHA {
		if _, err := gitx.Run(ctx, wt, "reset", "-q", "--hard", old.HeadSHA); err != nil {
			return fmt.Errorf("reset %s to %s: %w", old.Name, claimwork.Short(old.HeadSHA), err)
		}
	}
	if head, err = gitx.RevParse(ctx, wt, "HEAD"); err != nil {
		return fmt.Errorf("read the head of %s: %w", old.Name, err)
	}
	if head != old.HeadSHA {
		return fmt.Errorf("branch %s is at %s, not at its old head %s; reset it with `git reset --hard %s` in %s",
			old.Name, claimwork.Short(head), claimwork.Short(old.HeadSHA), old.HeadSHA, wt)
	}
	if !gitx.IsWorktreeOn(ctx, wt, old.Name) {
		return fmt.Errorf("worktree %s is not on %s after the restore; run `git checkout %s` in it", wt, old.Name, old.Name)
	}
	dirty, err := gitx.HasChanges(ctx, wt)
	if err != nil {
		return err
	}
	if dirty {
		return fmt.Errorf("worktree %s has changes after the restore; inspect it with `git status`", wt)
	}
	if err := k.Store.SaveBranch(ctx, old); err != nil {
		return fmt.Errorf("record %s back at %s: %w", old.Name, claimwork.Short(old.HeadSHA), err)
	}
	return nil
}

// rebaseInProgress reports whether a rebase is in progress in dir.
func rebaseInProgress(ctx context.Context, dir string) (bool, error) {
	for _, name := range []string{"rebase-merge", "rebase-apply"} {
		p, err := gitx.Run(ctx, dir, "rev-parse", "--git-path", name)
		if err != nil {
			return false, fmt.Errorf("locating %s in %s: %w", name, dir, err)
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if _, err := os.Stat(p); err == nil {
			return true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("checking %s: %w", p, err)
		}
	}
	return false, nil
}

// fix runs the fixer for a task whose gate turned red after a restack (KP7): the gate
// failure becomes the findings of an implement attempt.
// fixed reports whether the fixer got the task verified again.
func (k *keeper) fix(ctx context.Context, t store.Task, g gate.Result, wasPublished bool) (fixed bool, err error) {
	if err := k.Pipeline.RecordGateFailure(ctx, t.ID, g); err != nil {
		return false, k.claims().Block(ctx, t.ID, fmt.Sprintf("keeper: the gate failed after the restack and its failure could not be recorded for the fixer: %v", err))
	}
	if err := k.claims().Activity(ctx, t.ID, "fix"); err != nil {
		return false, err
	}
	k.claims().Logf("%s: the gate failed after the restack; running the fixer", t.ID)
	before, approved, err := k.approvedHead(ctx, t.ID, wasPublished)
	if err != nil {
		return false, err
	}
	var out pipeline.Outcome
	if err := k.lockTask(ctx, t.ID, func(lctx context.Context) (err error) {
		if out, err = k.Pipeline.Run(pipeline.WithAttemptOrigin(lctx, store.OriginKeepFix), t.ID); err != nil {
			return fmt.Errorf("fixer for %s: %w", t.ID, err)
		}
		return nil
	}); err != nil {
		return false, err
	}
	if out.Status != store.TaskVerified {
		// The pipeline already recorded the task's status and reason.
		k.res.Blocked = append(k.res.Blocked, Blocked{TaskID: t.ID, Reason: "keeper: the fixer did not get the gate green: " + out.Reason})
		k.claims().Logf("%s: blocked: the fixer did not get the gate green: %s", t.ID, out.Reason)
		return false, nil
	}
	k.res.Fixed = append(k.res.Fixed, t.ID)
	k.claims().Logf("%s: fixed at %s", t.ID, claimwork.Short(out.HeadSHA))
	if approved {
		if err := k.settleApproval(ctx, t.ID, before, out.HeadSHA); err != nil {
			return false, err
		}
	}
	if !wasPublished {
		return true, nil
	}
	return true, k.republish(ctx, t.ID)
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
		return fmt.Errorf("%s: read the tree of its head %s before the fixer to decide on its approval: %w", id, claimwork.Short(before), err)
	}
	treeAfter, err := gitx.TreeOf(ctx, k.Paths.Root, after)
	if err != nil {
		return fmt.Errorf("%s: read the tree of its head %s after the fixer to decide on its approval: %w", id, claimwork.Short(after), err)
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
		return fmt.Errorf("%s: count the files the fixer changed between %s and %s: %w", id, claimwork.Short(before), claimwork.Short(after), err)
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
// task is neither gated nor published: its step is marked stale and the goal restacks it again.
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
		return false, nil
	}
	k.step.MarkStale()
	k.claims().Logf("%s: its parent %s moved after this restack; not gated or published, restacking it again", t.ID, parent)
	return true, nil
}

// republish pushes a changed published task again. A refusal by the dependency rule is
// reported as waiting for its parent; any other failure blocks it.
func (k *keeper) republish(ctx context.Context, id string) error {
	return k.republishWith(ctx, id, false)
}

// republishWith re-publishes task id; skipGate publishes a head the gate did not pass at
// without running it (publish.Options.SkipGate), for CI to check.
func (k *keeper) republishWith(ctx context.Context, id string, skipGate bool) error {
	// Never push onto the review branch of a task that landed since it was read.
	if err := k.claims().Gone(ctx, id); err != nil {
		return err
	}
	if err := k.claims().Activity(ctx, id, "publish"); err != nil {
		return err
	}
	po := k.claims().PublishOptions(id)
	po.Out = nil // the pass logs the publish itself
	po.SkipGate = skipGate
	var step func(func())
	if k.step != nil {
		step = k.step.Serialize
	}
	r := publish.Republish(ctx, po, step)
	pr, err := r.Result, r.Err
	if r.Outcome == publish.WaitingForParent {
		parent := r.Parent
		k.res.NeedsRepublish = append(k.res.NeedsRepublish, syncer.NeedsRepublish{TaskID: id, After: parent, Reason: err.Error()})
		k.claims().Logf("%s: not re-published yet: %v", id, err)
		return nil
	}
	if r.Outcome != publish.Published {
		var de *publish.BranchDeletedError
		if errors.As(err, &de) {
			return k.deletedReviewBranch(ctx, id, err)
		}
		return k.claims().Block(ctx, id, fmt.Sprintf("keeper: re-publishing failed: %v", err))
	}
	k.res.Republished = append(k.res.Republished, syncer.Republished{TaskID: id, Ref: pr.Ref, SHA: pr.SHA, Parent: pr.Parent})
	k.claims().Logf("%s: republished %s at %s", id, pr.Ref, claimwork.Short(pr.SHA))
	publish.PrintHookReport(k.Out, os.Stderr, pr)
	return nil
}

// deletedReviewBranch blocks task id, whose re-publish failed with pubErr because its review
// branch was deleted: with the reason when its review was merged into a landed parent's
// branch, with pubErr otherwise.
func (k *keeper) deletedReviewBranch(ctx context.Context, id string, pubErr error) error {
	t, err := k.Store.GetTask(ctx, id)
	if err != nil {
		return err
	}
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", id, t.Status, err)
	}
	_, parentRef, ok, err := syncer.MergedIntoLandedParent(ctx, k.Store, k.Paths.Root, k.Cfg.Remote, t, br)
	if err != nil {
		return fmt.Errorf("check where the review of %s was merged: %w", id, err)
	}
	if ok {
		return k.claims().Block(ctx, id, syncer.MergedIntoLandedParentReason(id, parentRef, k.Cfg.BaseBranch))
	}
	return k.claims().Block(ctx, id, fmt.Sprintf("keeper: re-publishing failed: %v", pubErr))
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
