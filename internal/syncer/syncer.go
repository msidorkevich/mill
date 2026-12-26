// Package syncer brings mill's records in line with the remote after reviews merge (GT6, KP2,
// KP3): it marks merged tasks landed (published ones, and verified ones whose branch was merged
// directly), restacks their children, re-gates and re-publishes them, and marks goals landed.
//
// It takes no run lock: it claims each task (store.ClaimTasks) before changing its records or
// branches and releases the claim after its store updates. A busy task is left unchanged and
// reported in Result.Busy.
package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/approvalq"
	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/cleanup"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/fanin"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/restack"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// Merge detection methods, in the order they are tried.
const (
	MethodAncestor = "ancestor" // the published commit is in the base branch (merge or fast-forward)
	MethodPatch    = "patch"    // the base branch has a commit with the same patch (rebase or squash)
	MethodTrailer  = "trailer"  // the base branch has a commit with the task's Mill-Task trailer
	MethodMerged   = "merged"   // a verified task's branch head is in the base branch (merged without publishing)
)

// Options configure one sync.
type Options struct {
	Store *store.Store
	Cfg   config.Config
	Paths project.Paths
	Host  host.Host // runs the gate; nil means host.NewExec()
	Out   io.Writer // one progress line per action; nil discards
	// Stderr gets status hook failures; nil discards.
	Stderr io.Writer
	// Now is the clock the CI status query runs on; nil means time.Now.
	Now func() time.Time
	// SkipCIStatus leaves the CI status query to the caller (the keeper queries once at
	// the end of its pass).
	SkipCIStatus bool
	// ReportRedGate leaves a task whose gate fails after a restack unblocked and lists it in
	// Result.GateRed, for the caller to fix (the keeper). Off, such a task is blocked.
	ReportRedGate bool
	// QueueGate, when set, is called instead of gating a task the sync restacked, once its
	// new head is recorded (a task settled without a move is gated inline): it queues the
	// gate and the re-publish for later (the keeper's queued work), after the gates of the
	// task's parents in the pass were queued. nil gates inline.
	QueueGate func(ctx context.Context, t store.Task, br store.Branch) error
	// LeaveFanIn leaves tasks with several dependencies to the caller (the keeper restacks
	// them with conflict handling). Off, a moved fan-in task is restacked and a conflict
	// blocks it.
	LeaveFanIn bool
	// Home is the user's home directory, used to find the worktree root when cleaning up
	// landed tasks; "" means the current user's.
	Home string
	// Claimer claims each task before the sync changes it; the zero value means
	// store.NewClaimer("sync"). The role is only the label its claim activities start with;
	// liveness follows this process's mill subcommand (e.g. "run" inside `mill run`).
	Claimer store.Claimer
	// MaxParallelGates bounds the gates re-run after restacks at the same time (and across
	// every mill process); zero means Cfg.MaxParallelGates.
	MaxParallelGates int
	// GateSlotPoll is how often a gate waiting for a slot checks again; zero means
	// publish.DefaultGateSlotPoll.
	GateSlotPoll time.Duration
	// Pipeline runs the resolver and the verifier when a restack onto a single parent or the
	// base branch stops on a conflict (restack.Move); nil blocks the task on a conflict.
	Pipeline *pipeline.Pipeline
	// NewPipeline, used when Pipeline is nil, returns the pipeline of a restack that stopped on
	// a conflict, so a sync without one builds none. Restacks of one goal may call it at the
	// same time. An error ends the sync and leaves the task as it was.
	NewPipeline func() (*pipeline.Pipeline, error)
	// ResolveOrigin is recorded on the attempts the resolver and the verifier make; ""
	// means store.OriginResolve.
	ResolveOrigin string
	// DrainQueue drains the approval queue (approvalq.Drain) after the landings and
	// restacks, so a queued child publishes in the sync that lands its parent. Off (the
	// keeper, which drains the queue in its own step), the queue is left alone.
	DrainQueue bool
	// DrainMove moves a queued task whose publish conflicts with the base branch
	// (approvalq.Options.Move); nil blocks such a task.
	DrainMove func(ctx context.Context, task store.Task) error
	// Executor, when set, builds the executor of the sync's reconcile pass from the sync's
	// own (for the actions it leaves to it) and the pass's reconcile.Deps (the keeper). nil
	// uses the sync's executor.
	Executor func(sx *Executor, d reconcile.Deps) PassExecutor
	// Fetch fetches remote in dir before a re-check (reconcile.Deps.Fetch); nil means gitx.Fetch.
	Fetch func(ctx context.Context, dir, remote string) error
	// PassFetch fetches remote in dir at the start of the sync; nil means gitx.Fetch. It is
	// separate from Fetch so callers that observe the re-check fetches (keep) do not see it.
	PassFetch func(ctx context.Context, dir, remote string) error
	// Sleep waits between fetch attempts; nil means gitx.SleepContext.
	Sleep func(ctx context.Context, d time.Duration) error
	// MergeRecheckInterval is how long the sync's fetch stays fresh for the re-checks
	// (reconcile.Deps.MergeRecheckInterval); zero means reconcile.DefaultMergeRecheckInterval.
	MergeRecheckInterval time.Duration
	// BeforeAct is a test seam (reconcile.Deps.BeforeAct): it runs between the decision on a
	// task and the re-check before acting on it. nil in production.
	BeforeAct func(reconcile.Action)
	// Goal limits the sync to that goal's tasks: the reconcile pass (reconcile.Deps.Goal), the
	// goal landing check, the approval queue drain (DrainQueue) and the cleanup of landed tasks
	// cover only it. "" covers every goal.
	Goal string
	// TryAgent, when set, is asked for an agent slot before the resolver (Pipeline) starts on a
	// restack of taskID that stopped on a conflict. ok false leaves the task as it was before the move (not
	// blocked, branch unchanged) and lists it in Result.Skipped; the next sync moves it again.
	// With ok true, release is called once the resolver and its verifier have finished, on
	// success or failure. nil starts the resolver without asking (agents unlimited by the sync).
	TryAgent func(taskID string) (release func(), ok bool)
}

// Skipped is a task the sync decided to act on but left alone because it changed before the
// action: the next sync decides it again.
type Skipped struct {
	TaskID string `json:"task_id"`
	Reason string `json:"reason"`
}

// Busy is a task the sync would have changed but left alone because it is being worked on.
type Busy struct {
	TaskID string `json:"task_id"`
	Doing  string `json:"doing"` // what holds it, e.g. "attempt 2 (implementer) running"
}

// Landed is a task found merged on the remote.
type Landed struct {
	TaskID string `json:"task_id"`
	Method string `json:"method"`
	Commit string `json:"commit"`         // the base-branch commit that contains it
	Note   string `json:"note,omitempty"` // set for a trailer landing: its branches are kept
}

// Restacked is a task whose own commits were replayed onto a new base.
type Restacked struct {
	TaskID  string `json:"task_id"`
	Onto    string `json:"onto"`     // the base branch or the dependency's branch
	OntoSHA string `json:"onto_sha"` // the commit it now starts from
	OldHead string `json:"old_head"`
	NewHead string `json:"new_head"`
}

// Republished is a restacked task pushed again to its review branch.
type Republished struct {
	TaskID string `json:"task_id"`
	Ref    string `json:"ref"`
	SHA    string `json:"sha"`
	Parent string `json:"parent"`
	// PRURL is the pull request the republish hook printed, and PrevPRURL the one recorded
	// before; both are set only when the hook printed a different URL.
	PRURL     string `json:"pr_url,omitempty"`
	PrevPRURL string `json:"prev_pr_url,omitempty"`
}

// NeedsRepublish is a published task that was restacked but could not be re-published because
// its parent is not published at its current head. It stays published (its review branch shows
// the old commit) until the parent is published and sync runs again.
type NeedsRepublish struct {
	TaskID string `json:"task_id"`
	After  string `json:"after"` // the parent to publish first
	Reason string `json:"reason"`
}

// Blocked is a task the sync could not restack, gate or re-publish.
type Blocked struct {
	TaskID string `json:"task_id"`
	Reason string `json:"reason"`
}

// Waiting is a fan-in task whose restack conflicted while one of its parents had not moved
// onto its new base yet: it keeps its status and branch, and the next sync retries it.
type Waiting struct {
	TaskID string `json:"task_id"`
	Reason string `json:"reason"`
}

// Restored is a task blocked by a restack conflict that got its status back.
type Restored struct {
	TaskID string `json:"task_id"`
	Status string `json:"status"` // verified, published, ci-green or ci-red
}

// GateRed is a restacked task whose gate failed, left unblocked because ReportRedGate is set.
type GateRed struct {
	TaskID string      `json:"task_id"`
	Gate   gate.Result `json:"gate"`
}

// Cleaned is a task landed in this sync whose leftovers were removed (clean_on_land).
type Cleaned struct {
	TaskID       string `json:"task_id"`
	Worktree     string `json:"worktree,omitempty"`      // the worktree removed
	Branch       string `json:"branch,omitempty"`        // the local branch deleted
	RemoteBranch string `json:"remote_branch,omitempty"` // the review branch deleted on the remote
}

// NotCleaned is a cleanup step for a task landed in this sync that was skipped or failed. It
// never fails the sync; `mill clean` retries it.
type NotCleaned struct {
	TaskID string `json:"task_id"`
	Reason string `json:"reason"`
}

// BaseConflict is a published task whose branch conflicts with the base branch; rebase it
// with Command.
type BaseConflict struct {
	TaskID  string   `json:"task_id"`
	Base    string   `json:"base"`
	Files   []string `json:"files"`
	Command string   `json:"command"`
}

// Result is what one sync did.
type Result struct {
	Remote      string        `json:"remote"`
	BaseBranch  string        `json:"base_branch"`
	BaseSHA     string        `json:"base_sha"` // <remote>/<base_branch> after the fetch
	Landed      []Landed      `json:"landed"`
	Restacked   []Restacked   `json:"restacked"`
	Republished []Republished `json:"republished"`
	// NeedsRepublish lists restacked tasks whose re-publish waits for their parent.
	NeedsRepublish []NeedsRepublish `json:"needs_republish"`
	Blocked        []Blocked        `json:"blocked"`
	// Restored lists tasks blocked by an earlier restack conflict whose restack now
	// succeeded; they are back to the status they had.
	Restored []Restored `json:"restored"`
	// Waiting lists fan-in tasks left unchanged because a parent has not moved yet; they are
	// not blocked. Not in the JSON document yet: its field set is pinned by another change.
	Waiting     []Waiting `json:"-"`
	GoalsLanded []string  `json:"goals_landed"`
	// GateRed lists restacked tasks whose gate failed; only filled when ReportRedGate is set.
	GateRed []GateRed `json:"gate_red,omitempty"`
	// Cleaned lists tasks landed in this sync that were cleaned up (clean_on_land);
	// NotCleaned lists the cleanup steps that were skipped or failed.
	Cleaned    []Cleaned    `json:"cleaned"`
	NotCleaned []NotCleaned `json:"not_cleaned"`
	// Conflicting lists published tasks that conflict with the base branch and were left
	// unchanged: they get no restack from a sync.
	Conflicting []BaseConflict `json:"conflicting,omitempty"`
	// Busy lists tasks left unchanged because they are being worked on; run sync again later.
	Busy []Busy `json:"busy"`
	// Skipped lists tasks that changed between the decision and the action; run sync again.
	Skipped []Skipped `json:"skipped"`
	// CI lists the CI status changes the status hook reported at the end of the sync.
	CI []cistatus.Change `json:"ci"`
	// Queue is what the sync did with the approval queue; empty unless DrainQueue is set.
	Queue approvalq.Result `json:"queue"`
}

type syncer struct {
	Options
	upstream string // <remote>/<base_branch>
	res      *Result
	step     *Step[*Result] // the task being restacked in a pipelined goal; nil runs inline
	// serial serializes the publishes of an inline syncer run from a pipelined step's work.
	serial func(func())
	w      *claimwork.Worker
	// fanInBad are the fan-in tasks keepGoingFanIn reported; shared by the steps of a sync.
	fanInBad map[string]bool
	// fetchedAt is when the sync last fetched; shared by the steps of a sync.
	fetchedAt *fetchClock
}

// fetchClock is when a sync last fetched the remote.
type fetchClock struct {
	mu   sync.Mutex
	last time.Time
}

// landedMeanwhile checks, before task id is re-gated or re-published, whether its review merged
// since the sync's fetch (fetching again once that is older than MergeRecheckInterval), and
// lands it if so. A failed fetch is an error: the task is not taken for unmerged. The caller
// holds the task's claim.
func (s *syncer) landedMeanwhile(ctx context.Context, id string) (bool, error) {
	interval := s.MergeRecheckInterval
	if interval == 0 {
		interval = reconcile.DefaultMergeRecheckInterval
	}
	if s.fetchedAt == nil {
		s.fetchedAt = &fetchClock{}
	}
	if err := func() error {
		s.fetchedAt.mu.Lock()
		defer s.fetchedAt.mu.Unlock()
		now := time.Now()
		if s.Now != nil {
			now = s.Now()
		}
		if interval > 0 && !s.fetchedAt.last.IsZero() && now.Sub(s.fetchedAt.last) < interval {
			return nil
		}
		fetch := s.Fetch
		if fetch == nil {
			fetch = gitx.Fetch
		}
		if err := fetch(ctx, s.Paths.Root, s.Cfg.Remote); err != nil {
			return fmt.Errorf("fetch %s to check whether %s merged before re-gating it: %w; check the remote and run `mill sync` again", s.Cfg.Remote, id, err)
		}
		s.fetchedAt.last = now
		return nil
	}(); err != nil {
		return false, err
	}
	method, commit, err := s.detectMerge(ctx, id)
	if err != nil {
		return false, fmt.Errorf("check whether %s merged before re-gating it: %w", id, err)
	}
	if method == "" {
		return false, nil
	}
	br, err := s.Store.GetBranch(ctx, id)
	if err != nil {
		return false, fmt.Errorf("load the branch of %s, which merged: %w", id, err)
	}
	return true, s.land(ctx, id, method, commit, map[string]string{"published_sha": br.PublishedSHA})
}

// nowTime is the current time of the sync.
func (s *syncer) nowTime() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// add appends the lists of o to r.
func (r *Result) add(o *Result) {
	r.Landed = append(r.Landed, o.Landed...)
	r.Restacked = append(r.Restacked, o.Restacked...)
	r.Republished = append(r.Republished, o.Republished...)
	r.NeedsRepublish = append(r.NeedsRepublish, o.NeedsRepublish...)
	r.Blocked = append(r.Blocked, o.Blocked...)
	r.Restored = append(r.Restored, o.Restored...)
	r.Waiting = append(r.Waiting, o.Waiting...)
	r.GoalsLanded = append(r.GoalsLanded, o.GoalsLanded...)
	r.GateRed = append(r.GateRed, o.GateRed...)
	r.Cleaned = append(r.Cleaned, o.Cleaned...)
	r.NotCleaned = append(r.NotCleaned, o.NotCleaned...)
	r.Conflicting = append(r.Conflicting, o.Conflicting...)
	r.Busy = append(r.Busy, o.Busy...)
	r.Skipped = append(r.Skipped, o.Skipped...)
}

// Stack pipelines the restacks of a goal's tasks (sync and the keeper): restacking a child
// needs only its parent's new head, so each task is restacked in stack order while the gate
// and publish of the tasks restacked before it run in their own goroutines (bounded by the gate
// slots). A step whose parent failed is told so and its gate is cancelled. Results and
// progress are kept per step and handed back in stack order.
type Stack[R any] struct {
	steps []*Step[R]
	byID  map[string]*Step[R]
	next  int        // first step not yet drained
	pub   sync.Mutex // one publish at a time: they fetch and push in the shared repository
}

// NewStack is an empty stack.
func NewStack[R any]() *Stack[R] { return &Stack[R]{byID: map[string]*Step[R]{}} }

// Step is one task of a Stack.
type Step[R any] struct {
	TaskID  string
	Res     R            // what the step did; written only by the step
	Out     bytes.Buffer // its progress lines
	st      *Stack[R]
	parents []*Step[R]
	job     func(ctx, gctx context.Context) (ok bool, err error)
	started bool
	done    chan struct{}
	ok      bool // set before done closes: children may go on
	stale   bool // set by the job: restacked onto a parent head that moved since; restack again
	err     error
}

// Add appends the step of task id, whose dependencies are deps, with result res.
func (st *Stack[R]) Add(id string, deps []string, res R) *Step[R] {
	p := &Step[R]{TaskID: id, Res: res, st: st, done: make(chan struct{})}
	for _, d := range deps {
		if q, ok := st.byID[d]; ok {
			p.parents = append(p.parents, q)
		}
	}
	st.steps = append(st.steps, p)
	st.byID[id] = p
	return p
}

// Defer sets the work to run in the background once the restack is done (the gate and
// publish). gctx is cancelled when a parent fails; ok false tells the children to stop.
func (p *Step[R]) Defer(job func(ctx, gctx context.Context) (ok bool, err error)) { p.job = job }

// Pending reports whether deferred work waits to be started.
func (p *Step[R]) Pending() bool { return p.job != nil && !p.started }

// Drop discards deferred work that will not run.
func (p *Step[R]) Drop() { p.job = nil }

// Start runs the deferred work in a goroutine; release runs once it is done, on every path.
func (p *Step[R]) Start(ctx context.Context, release func() error) {
	p.started = true
	go func() {
		gctx, cancel := context.WithCancel(ctx)
		stop := make(chan struct{})
		go func() {
			for _, q := range p.parents {
				select {
				case <-q.done:
					if !q.ok {
						cancel()
						return
					}
				case <-stop:
					return
				}
			}
		}()
		ok, err := p.job(ctx, gctx)
		close(stop)
		cancel()
		if rerr := release(); rerr != nil {
			err = errors.Join(err, rerr)
		}
		p.ok, p.err = ok && err == nil, err
		close(p.done)
	}()
}

// Finish ends a step whose work did not go to the background. It does nothing once started.
func (p *Step[R]) Finish() {
	if p.started {
		return
	}
	p.started = true
	p.ok = true
	close(p.done)
}

// WaitParents waits until the step's parents in the stack are done and returns the first
// that failed, "" when none did. A stale parent does not count as failed (see StaleParent).
func (p *Step[R]) WaitParents(ctx context.Context) (string, error) {
	for _, q := range p.parents {
		select {
		case <-q.done:
			if !q.ok && !q.stale {
				return q.TaskID, nil
			}
		case <-ctx.Done():
			return "", fmt.Errorf("wait for %s: %w", q.TaskID, ctx.Err())
		}
	}
	return "", nil
}

// StaleParent is the first parent marked stale, "" when none is. Call it after WaitParents.
func (p *Step[R]) StaleParent() string {
	for _, q := range p.parents {
		if q.stale {
			return q.TaskID
		}
	}
	return ""
}

// ParentIDs are the tasks of the step's parents in the stack.
func (p *Step[R]) ParentIDs() []string {
	ids := make([]string, 0, len(p.parents))
	for _, q := range p.parents {
		ids = append(ids, q.TaskID)
	}
	return ids
}

// MarkStale records, from the step's deferred work, that the task was restacked onto a parent
// head that has moved since: it is neither gated nor published and must be restacked again.
// Its children count as stale too.
func (p *Step[R]) MarkStale() { p.stale = true }

// Stale lists the tasks of the drained steps marked stale, in stack order.
func (st *Stack[R]) Stale() []string {
	var ids []string
	for _, p := range st.steps[:st.next] {
		if p.stale {
			ids = append(ids, p.TaskID)
		}
	}
	return ids
}

// Serialize runs fn while no other step of the stack runs a serialized fn.
func (p *Step[R]) Serialize(fn func()) {
	p.st.pub.Lock()
	defer p.st.pub.Unlock()
	fn()
}

// Drain hands the finished steps not handed yet to emit, in stack order, stopping at the
// first one still running; with wait it waits for every step. It returns the errors of the
// steps it handed.
func (st *Stack[R]) Drain(wait bool, emit func(*Step[R])) error {
	var errs []error
	for st.next < len(st.steps) {
		p := st.steps[st.next]
		if wait {
			<-p.done
		} else {
			select {
			case <-p.done:
			default:
				return errors.Join(errs...)
			}
		}
		emit(p)
		errs = append(errs, p.err)
		st.next++
	}
	return errors.Join(errs...)
}

// newResult is an empty result whose lists are empty rather than nil.
func newResult(o Options) Result {
	return Result{Remote: o.Cfg.Remote, BaseBranch: o.Cfg.BaseBranch,
		Landed: []Landed{}, Restacked: []Restacked{}, Republished: []Republished{}, NeedsRepublish: []NeedsRepublish{}, Blocked: []Blocked{}, Restored: []Restored{}, Waiting: []Waiting{},
		GoalsLanded: []string{}, Cleaned: []Cleaned{}, NotCleaned: []NotCleaned{}, Busy: []Busy{}, Skipped: []Skipped{}, CI: []cistatus.Change{},
		Queue: approvalq.Result{Published: []approvalq.Published{}, Waiting: []approvalq.Waiting{}}}
}

// Sync fetches the remote, marks merged tasks landed, restacks and re-publishes their
// children and marks fully landed goals. Problems with one task block that task and are
// reported in the result; an error means the sync itself could not continue.
func Sync(ctx context.Context, o Options) (Result, error) {
	res := newResult(o)
	if o.Claimer.Owner == "" {
		o.Claimer = store.NewClaimer("sync")
	}
	root := o.Paths.Root
	if o.Cfg.Remote == "" {
		return res, fmt.Errorf("no remote is set; set `remote` in %s", o.Paths.Config)
	}
	if _, err := gitx.RemoteURL(ctx, root, o.Cfg.Remote); err != nil {
		if !gitx.NoSuchRemote(err) {
			return res, fmt.Errorf("read remote %q: %w; fix the cause and run again", o.Cfg.Remote, err)
		}
		return res, fmt.Errorf("remote %q is not configured in git; add it with `git remote add %s <url>` or set `remote` in %s to an existing remote",
			o.Cfg.Remote, o.Cfg.Remote, o.Paths.Config)
	}
	if err := gitx.FetchRetry(ctx, o.PassFetch, o.Sleep, root, o.Cfg.Remote); err != nil {
		return res, err
	}
	s := newSyncer(o, &res, nil)
	s.fetchedAt = &fetchClock{last: s.nowTime()}
	tip, err := gitx.RevParse(ctx, root, "refs/remotes/"+s.upstream)
	if err != nil {
		return res, fmt.Errorf("remote %s has no branch %s, so merges cannot be detected; push %s to %s first",
			o.Cfg.Remote, o.Cfg.BaseBranch, o.Cfg.BaseBranch, o.Cfg.Remote)
	}
	res.BaseSHA = tip

	// One reconcile pass decides what to land, restack, gate, re-publish and block; the
	// executor carries it out, pipelining each goal's restacks.
	d := reconcile.Deps{Store: o.Store, Cfg: o.Cfg, Paths: o.Paths, DetectMerge: s.detectMerge,
		Now: o.Now, Fetch: o.Fetch, Sleep: o.Sleep, MergeRecheckInterval: o.MergeRecheckInterval, Fetched: &reconcile.Fetched{}, BeforeAct: o.BeforeAct,
		Goal: o.Goal}
	sx := newExecutor(s)
	var ex PassExecutor = sx
	if o.Executor != nil {
		ex = o.Executor(sx, d)
	}
	// An executor that asks for another pass (Again) gets one; each pass reads the store anew.
	passes := func() error {
		for {
			rep, err := reconcile.Run(ctx, d, ex)
			if err = errors.Join(err, ex.Drain()); err != nil {
				return err
			}
			for _, sk := range rep.Skipped {
				res.Skipped = append(res.Skipped, Skipped{TaskID: sk.TaskID, Reason: sk.Reason})
				s.w.Logf("%s: skipped: %s", sk.TaskID, sk.Reason)
			}
			if !ex.Again() {
				return nil
			}
		}
	}
	if err := passes(); err != nil {
		return res, err
	}
	// The forge reported a parent's review merged that the fetched base lacked: the merge may
	// have reached the base since the fetch, so fetch once more and decide again.
	if len(sx.missing) > 0 {
		s.w.Logf("%s: the forge reports a parent review merged that %s lacks; fetching %s again", strings.Join(sx.missing, ", "), s.upstream, o.Cfg.Remote)
		if err := gitx.FetchRetry(ctx, o.PassFetch, o.Sleep, root, o.Cfg.Remote); err != nil {
			return res, err
		}
		s.fetchedAt.mu.Lock()
		s.fetchedAt.last = s.nowTime()
		s.fetchedAt.mu.Unlock()
		if res.BaseSHA, err = gitx.RevParse(ctx, root, "refs/remotes/"+s.upstream); err != nil {
			return res, fmt.Errorf("remote %s has no branch %s after fetching it again: %w; check the remote and run `mill sync` again", o.Cfg.Remote, o.Cfg.BaseBranch, err)
		}
		sx.refetched = true
		if err := passes(); err != nil {
			return res, err
		}
	}
	goals, err := s.goals(ctx)
	if err != nil {
		return res, err
	}
	for _, g := range goals {
		landed, err := LandGoalIfFinished(ctx, o.Store, g.ID)
		if err != nil {
			return res, err
		}
		if landed {
			res.GoalsLanded = append(res.GoalsLanded, g.ID)
			s.w.Logf("goal %s: landed", g.ID)
		}
	}
	if o.DrainQueue {
		// After the landings and restacks, so a child whose parent landed in this sync
		// publishes now.
		q, err := approvalq.Drain(ctx, approvalq.Options{Store: o.Store, Cfg: o.Cfg, Worker: s.w, Out: o.Out, Goal: o.Goal, Move: o.DrainMove})
		res.Queue.Published = append(res.Queue.Published, q.Published...)
		res.Queue.Waiting = append(res.Queue.Waiting, q.Waiting...)
		if err != nil {
			return res, fmt.Errorf("drain the approval queue: %w", err)
		}
	}
	// Last, so that children of landed tasks were restacked off their branches first.
	s.cleanLanded(ctx)
	if o.SkipCIStatus {
		return res, nil
	}
	// After the restacks and re-publishes, so re-published tasks are queried at their new head.
	changes, err := cistatus.Poll(ctx, cistatus.Options{Store: o.Store, Cfg: o.Cfg, Root: root, Out: o.Out, Stderr: o.Stderr, Now: o.Now})
	res.CI = append(res.CI, changes...)
	if _, err := cistatus.ReportFailures(ctx, err, o.Stderr, o.Out); err != nil {
		return res, err
	}
	return res, nil
}

// Restore gives task id, blocked by a restack conflict and since restacked by hand onto onto
// (`mill task rebase`), back the status it had: it re-runs the gate and re-publishes a
// published task, as a sync does after a restack. The caller holds the task's claim. A task
// not blocked by a restack is left alone.
func Restore(ctx context.Context, o Options, id, onto string) (Result, error) {
	res := newResult(o)
	t, err := o.Store.GetTask(ctx, id)
	if err != nil {
		return res, err
	}
	if !claimwork.RestackBlocked(t) {
		return res, nil
	}
	br, err := o.Store.GetBranch(ctx, id)
	if err != nil {
		return res, fmt.Errorf("task %s is blocked but its branch cannot be loaded: %w", id, err)
	}
	s := newSyncer(o, &res, nil)
	return res, s.settle(ctx, t, br, onto, false)
}

// goals are the goals the sync covers: Options.Goal alone when set, else every goal.
func (s *syncer) goals(ctx context.Context) ([]store.Goal, error) {
	if s.Goal == "" {
		return s.Store.ListGoals(ctx)
	}
	g, err := s.Store.GetGoal(ctx, s.Goal)
	if err != nil {
		return nil, fmt.Errorf("goal %s: %w", s.Goal, err)
	}
	return []store.Goal{g}, nil
}

// cleanLanded removes what the tasks landed in this sync, and earlier ones that still have a
// branch (landedDependents), leave behind, as clean_on_land says.
// A dirty worktree is kept; failures are reported in the result and never stop the sync.
func (s *syncer) cleanLanded(ctx context.Context) {
	mode := s.Cfg.CleanOnLand
	if mode == "off" {
		return
	}
	var candidates []string
	methods := map[string]string{}
	for _, l := range s.res.Landed {
		if g, _ := store.SplitTaskID(l.TaskID); s.Goal != "" && g != s.Goal {
			continue
		}
		candidates = append(candidates, l.TaskID)
		methods[l.TaskID] = l.Method
	}
	holders, extra, err := s.landedDependents(ctx, candidates)
	if err != nil {
		s.res.NotCleaned = append(s.res.NotCleaned, NotCleaned{Reason: fmt.Sprintf("find dependents of landed tasks: %v; run `mill sync` again", err)})
		s.w.Logf("not cleaned up: find dependents of landed tasks: %v", err)
		return
	}
	candidates = append(candidates, extra...)
	if len(candidates) == 0 {
		return
	}
	o := cleanup.Options{Store: s.Store, Root: s.Paths.Root, Remote: s.Cfg.Remote, DeleteRemote: mode == "all", KeepDirty: true, Claimer: s.Claimer}
	notCleaned := func(id, reason string) {
		s.res.NotCleaned = append(s.res.NotCleaned, NotCleaned{TaskID: id, Reason: reason})
		s.w.Logf("%s: not cleaned up: %s", id, reason)
	}
	cleaned := false
	for _, id := range candidates {
		if hs := holders[id]; len(hs) > 0 {
			notCleaned(id, "kept for running dependents: "+strings.Join(hs, ", "))
			continue
		}
		method, ok := methods[id]
		if !ok {
			m, err := s.landedMethod(ctx, id)
			if err != nil {
				notCleaned(id, fmt.Sprintf("read how it landed: %v; run `mill sync` again", err))
				continue
			}
			method = m
		}
		// A trailer is weaker evidence than the published commit or its patch: whatever
		// clean_on_land says, the branches stay until someone checks and runs `mill clean`.
		if method == MethodTrailer {
			s.res.NotCleaned = append(s.res.NotCleaned, NotCleaned{TaskID: id, Reason: TrailerNote(id)})
			s.w.Logf("%s: %s", id, TrailerNote(id))
			continue
		}
		l := Landed{TaskID: id}
		r, err := cleanup.Task(ctx, o, l.TaskID)
		if err != nil {
			notCleaned(l.TaskID, fmt.Sprintf("load its branch: %v; run `mill clean`", err))
			continue
		}
		if r.Busy != "" {
			notCleaned(l.TaskID, fmt.Sprintf("busy (%s); run `mill clean` once it finishes", r.Busy))
			continue
		}
		if r.Kept != "" {
			notCleaned(l.TaskID, r.Kept)
		}
		for _, sk := range r.Skipped {
			if !sk.Expected {
				notCleaned(l.TaskID, sk.Why)
			}
		}
		for _, f := range r.Failures {
			notCleaned(l.TaskID, fmt.Sprintf("%s: %v; fix the cause and run `mill clean`", f.Step, f.Err))
		}
		if !r.Cleaned() {
			continue
		}
		cleaned = true
		s.res.Cleaned = append(s.res.Cleaned, Cleaned{TaskID: l.TaskID, Worktree: r.Worktree, Branch: r.Branch, RemoteBranch: r.RemoteBranch})
		var parts []string
		if r.Worktree != "" {
			parts = append(parts, "worktree "+r.Worktree)
		}
		if r.Branch != "" {
			parts = append(parts, "branch "+r.Branch)
		}
		if r.RemoteBranch != "" {
			parts = append(parts, s.Cfg.Remote+"/"+r.RemoteBranch)
		}
		s.w.Logf("%s: cleaned up %s", l.TaskID, strings.Join(parts, ", "))
	}
	if !cleaned {
		return
	}
	home := s.Home
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			s.res.NotCleaned = append(s.res.NotCleaned, NotCleaned{Reason: fmt.Sprintf("find home directory to prune empty worktree directories: %v", err)})
			s.w.Logf("not cleaned up: find home directory: %v", err)
			return
		}
		home = h
	}
	if _, err := cleanup.PruneEmptyDirs(nil, s.Cfg.Worktrees(s.Paths.Root, home), false); err != nil {
		s.res.NotCleaned = append(s.res.NotCleaned, NotCleaned{Reason: err.Error()})
		s.w.Logf("not cleaned up: %v", err)
	}
}

// landedMethod returns the method of the newest task-landed event of task id, or "" when it
// has none.
func (s *syncer) landedMethod(ctx context.Context, id string) (string, error) {
	evs, err := s.Store.TaskEvents(ctx, id)
	if err != nil {
		return "", err
	}
	method := ""
	for _, e := range evs {
		if e.Kind != "task-landed" {
			continue
		}
		var d struct {
			Method string `json:"method"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return "", fmt.Errorf("task-landed event %d of %s is unreadable: %w", e.Seq, id, err)
		}
		method = d.Method
	}
	return method, nil
}

// remoteReviews returns the commits of the remote's review branches by branch name, as of the
// sync's fetch and mill's own pushes since.
func (s *syncer) remoteReviews(ctx context.Context) (map[string]string, error) {
	prefix := "refs/remotes/" + s.Cfg.Remote + "/"
	out, err := gitx.Run(ctx, s.Paths.Root, "for-each-ref", "--format=%(objectname) %(refname)", prefix+gitx.ReviewPrefix)
	if err != nil {
		return nil, fmt.Errorf("list the review branches of %s: %w", s.Cfg.Remote, err)
	}
	reviews := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if sha, ref, ok := strings.Cut(line, " "); ok {
			reviews[strings.TrimPrefix(ref, prefix)] = sha
		}
	}
	return reviews, nil
}

// landedDependents finds, for the landed tasks in landedNow and for earlier landed tasks that
// left a branch behind, the tasks that keep the branch alive: a dependent that is busy or
// still has the branch as its recorded base, or a review still published onto it. It returns those tasks by landed task, and the
// earlier landed tasks (not in landedNow) that still have a branch to clean up: the local one,
// or with clean_on_land "all" a review branch still on the remote at the published commit,
// such as one re-created by a push that raced the merge and the cleanup.
func (s *syncer) landedDependents(ctx context.Context, landedNow []string) (map[string][]string, []string, error) {
	now := map[string]bool{}
	for _, id := range landedNow {
		now[id] = true
	}
	busy := map[string]bool{}
	for _, b := range s.res.Busy {
		busy[b.TaskID] = true
	}
	goals, err := s.goals(ctx)
	if err != nil {
		return nil, nil, err
	}
	var reviews map[string]string
	if s.Cfg.CleanOnLand == "all" {
		if reviews, err = s.remoteReviews(ctx); err != nil {
			return nil, nil, err
		}
	}
	// left tells whether the earlier landed task of branch b left a branch to clean up. A
	// trailer landing keeps its review branch, so that alone is nothing to clean up.
	left := func(b store.Branch) (bool, error) {
		if gitx.BranchExists(ctx, s.Paths.Root, b.Name) {
			return true, nil
		}
		if b.PublishedSHA == "" || reviews[b.PublishedRef] != b.PublishedSHA {
			return false, nil
		}
		method, err := s.landedMethod(ctx, b.TaskID)
		return method != MethodTrailer, err
	}
	holders := map[string][]string{}
	var extra []string
	seen := map[string]bool{}
	for _, g := range goals {
		tasks, err := s.Store.GoalTasks(ctx, g.ID)
		if err != nil {
			return nil, nil, err
		}
		for _, t := range tasks {
			if t.Status == store.TaskLanded {
				// An earlier landed task kept for its dependents is cleaned once none holds it.
				if now[t.ID] || seen[t.ID] {
					continue
				}
				lb, err := s.Store.GetBranch(ctx, t.ID)
				if errors.Is(err, store.ErrNotFound) {
					continue
				}
				if err != nil {
					return nil, nil, fmt.Errorf("landed task %s: load its branch: %w", t.ID, err)
				}
				ok, err := left(lb)
				if err != nil {
					return nil, nil, fmt.Errorf("landed task %s: read how it landed: %w", t.ID, err)
				}
				if ok {
					seen[t.ID] = true
					extra = append(extra, t.ID)
				}
				continue
			}
			// A dropped task never runs again, so it holds no branch.
			if t.Status == store.TaskDropped {
				continue
			}
			deps, err := s.Store.TaskDeps(ctx, t.ID)
			if err != nil {
				return nil, nil, err
			}
			// A review published onto the branch of a landed task through an empty dependency
			// still targets that branch until it moves onto the base branch.
			hb, err := s.Store.GetBranch(ctx, t.ID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, nil, fmt.Errorf("task %s: load its branch: %w", t.ID, err)
			}
			if on, ok := strings.CutPrefix(hb.PublishedOnto, gitx.ReviewPrefix); ok && !slices.Contains(deps, on) {
				holders[on] = append(holders[on], t.ID)
			}
			for _, d := range deps {
				dt, err := s.Store.GetTask(ctx, d)
				if err != nil {
					return nil, nil, err
				}
				if dt.Status != store.TaskLanded {
					continue
				}
				db, err := s.Store.GetBranch(ctx, d)
				if err != nil {
					return nil, nil, fmt.Errorf("landed task %s has no branch: %w", d, err)
				}
				dLeft, err := left(db)
				if err != nil {
					return nil, nil, fmt.Errorf("landed task %s: read how it landed: %w", d, err)
				}
				tb, err := s.Store.GetBranch(ctx, t.ID)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return nil, nil, fmt.Errorf("task %s: load its branch: %w", t.ID, err)
				}
				if t.Status == store.TaskRunning || busy[t.ID] || (err == nil && tb.Base == db.Name) {
					if !now[d] && !dLeft {
						continue
					}
					holders[d] = append(holders[d], t.ID)
				}
				if !now[d] && !seen[d] && dLeft {
					seen[d] = true
					extra = append(extra, d)
				}
			}
		}
	}
	return holders, extra, nil
}

// publishedLanding is landedBy for the published task id with branch br.
func (s *syncer) publishedLanding(ctx context.Context, id string, br store.Branch) (method, commit string, err error) {
	if br.PublishedSHA == "" {
		return "", "", fmt.Errorf("task %s is published but has no recorded published commit; publish it again with `mill review approve %s`", id, id)
	}
	method, commit, err = s.landedBy(ctx, id, br.PublishedSHA)
	if err != nil {
		return "", "", fmt.Errorf("merge detection for %s: %w", id, err)
	}
	return method, commit, nil
}

// mergedLanding reports whether the branch head of the verified task id is in the base branch:
// method is MethodMerged and commit the base-branch commit that contains it, or both are "".
func (s *syncer) mergedLanding(ctx context.Context, id string, br store.Branch) (method, commit string, err error) {
	if br.HeadSHA == "" {
		return "", "", fmt.Errorf("task %s is verified but has no recorded head commit; run `mill task show %s`", id, id)
	}
	// A branch without commits of its own is trivially in the base branch.
	if br.HeadSHA == br.BaseSHA || br.HeadSHA == br.StartSHA {
		return "", "", nil
	}
	root := s.Paths.Root
	in, err := gitx.IsAncestor(ctx, root, br.HeadSHA, s.upstream)
	if err != nil {
		return "", "", fmt.Errorf("merge detection for %s: %w", id, err)
	}
	if !in {
		return "", "", nil
	}
	commit, err = gitx.ContainingCommit(ctx, root, s.upstream, br.HeadSHA)
	if err != nil {
		return "", "", fmt.Errorf("merge detection for %s: %w", id, err)
	}
	return MethodMerged, commit, nil
}

// land records a task as landed in commit and reports it. A task in a status that may not
// become landed directly (running without a live claim, pending after a recovery) gets there
// through allowed transitions, its return_status cleared (store.LandMerged).
func (s *syncer) land(ctx context.Context, id, method, commit string, data map[string]string) error {
	if err := s.Store.LandMerged(ctx, id, s.landReason()); err != nil {
		return fmt.Errorf("%s landed in %s but recording it failed: %w", id, strx.Short(commit), err)
	}
	return s.landed(ctx, id, method, commit, data)
}

// landReason is the reason recorded on the statuses a task passes through to become landed.
func (s *syncer) landReason() string {
	return "its published commit reached " + s.upstream
}

// landed records the task-landed event of task id, whose status is landed now, and reports it.
func (s *syncer) landed(ctx context.Context, id, method, commit string, data map[string]string) error {
	data["method"], data["commit"], data["upstream"] = method, commit, s.upstream
	note := ""
	if method == MethodTrailer {
		note = TrailerNote(id)
		data["note"] = note
	}
	goalID, _ := store.SplitTaskID(id)
	if _, err := s.Store.AppendEvent(ctx, "task-landed", goalID, id, data); err != nil {
		return fmt.Errorf("%s landed in %s but recording the event failed: %w", id, strx.Short(commit), err)
	}
	s.res.Landed = append(s.res.Landed, Landed{TaskID: id, Method: method, Commit: commit, Note: note})
	if note != "" {
		s.w.Logf("%s: landed in %s (%s): %s", id, strx.Short(commit), method, note)
		return nil
	}
	s.w.Logf("%s: landed in %s (%s)", id, strx.Short(commit), method)
	return nil
}

// TrailerNote is what a sync says about task id landed by trailer only: its branches are kept,
// since a Mill-Task trailer is weaker evidence than the published commit or its patch.
func TrailerNote(id string) string {
	return fmt.Sprintf("landed by trailer only; branches kept, remove them with `mill clean %s` after checking", id)
}

// landedBy tries the three detection methods in order and returns the first that matches and
// the base-branch commit that contains the task. method is "" when the task has not landed.
func (s *syncer) landedBy(ctx context.Context, id, published string) (method, commit string, err error) {
	root := s.Paths.Root
	in, err := gitx.IsAncestor(ctx, root, published, s.upstream)
	if err != nil {
		return "", "", err
	}
	if in {
		c, err := gitx.ContainingCommit(ctx, root, s.upstream, published)
		if err != nil {
			return "", "", err
		}
		return MethodAncestor, c, nil
	}
	same, err := gitx.PatchLanded(ctx, root, s.upstream, published)
	if err != nil {
		return "", "", err
	}
	if same {
		c, ok, err := gitx.FindPatch(ctx, root, s.upstream, published)
		if err != nil {
			return "", "", err
		}
		if !ok {
			return "", "", fmt.Errorf("git cherry says %s has the patch of %s, but no commit with that patch was found", s.upstream, strx.Short(published))
		}
		return MethodPatch, c, nil
	}
	// The trailer is searched only in commits after the published one, and counts only with
	// this repository's Mill-Repo id or none.
	if published == "" {
		return "", "", nil
	}
	repoID, err := s.Store.RepoID(ctx, root)
	if err != nil {
		return "", "", err
	}
	c, ok, err := gitx.FindTrailer(ctx, root, published, s.upstream, id, repoID)
	if err != nil {
		return "", "", err
	}
	if ok {
		return MethodTrailer, c, nil
	}
	return "", "", nil
}

// restackFanIn restacks a fan-in task whose dependencies moved or landed onto its deepest
// parent, merging the others again. Conflicts are not resolved: they leave its branch unchanged
// and block the task, unless a parent has not moved onto its own new base yet: then the task
// waits (Task.RestackWait) and every sync retries it, moved or not.
func (s *syncer) restackFanIn(ctx context.Context, t store.Task, br store.Branch) error {
	tg, err := fanin.Plan(ctx, s.Store, s.Cfg, s.Paths.Root, t)
	if err != nil {
		return s.keepGoingFanIn(ctx, t.ID, err)
	}
	if tg.Wait != "" || br.HeadSHA == "" {
		return nil
	}
	moved, err := tg.Moved(ctx, s.Paths.Root, br)
	if err != nil {
		return fmt.Errorf("compare fan-in task %s with its dependencies: %w", t.ID, err)
	}
	if !moved && t.RestackWait == "" {
		if claimwork.RestackBlocked(t) && !claimwork.FlakyHeld(t, br) {
			// The dependencies are back where the task starts: nothing to restack.
			return s.w.WithClaim(ctx, t.ID, t.Status, func() error { return s.settle(ctx, t, br, tg.Onto, false) })
		}
		return nil
	}
	return s.w.WithClaim(ctx, t.ID, t.Status, func() error { return s.restackFanInClaimed(ctx, t, br, tg) })
}

// keepGoingFanIn skips fan-in task id, whose restack target could not be worked out because of
// err (for example, its goal's plan is unreadable), and reports it once per sync: the other
// tasks go on. Once ctx is cancelled err is returned.
func (s *syncer) keepGoingFanIn(ctx context.Context, id string, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("fan-in task %s: %w", id, err)
	}
	if s.fanInBad[id] {
		return nil
	}
	if s.fanInBad != nil {
		s.fanInBad[id] = true
	}
	reason := fmt.Sprintf("cannot tell what to restack it onto: %v", err)
	s.res.Skipped = append(s.res.Skipped, Skipped{TaskID: id, Reason: reason})
	s.w.Logf("%s: skipped: %s", id, reason)
	return nil
}

// restackFanInClaimed restacks the claimed fan-in task t onto tg.
func (s *syncer) restackFanInClaimed(ctx context.Context, t store.Task, br store.Branch, tg fanin.Target) (err error) {
	if err := s.w.Activity(ctx, t.ID, "restack"); err != nil {
		return err
	}
	// The background gate and publish start only once this returned, and set their own phase.
	defer func() {
		err = s.ops().ClearMovePhase(ctx, t.ID, err)
	}()
	// The body records its outcome: an error LockWorktree returns is the lock's.
	var ok bool
	var fr fanin.Result
	var perr, rerr error
	if lerr := claimwork.LockWorktree(ctx, br.Worktree, br.Name, func(lctx context.Context) error {
		if ok, perr = s.w.Preflight(lctx, t, br, tg.Onto); perr != nil || !ok {
			return nil
		}
		if perr = s.ops().SetMovePhase(lctx, t.ID, store.MovePhaseRebasing(tg.Onto)); perr != nil {
			return nil
		}
		fr, rerr = fanin.Restack(lctx, fanin.Options{Branch: br, Target: tg})
		return nil
	}); lerr != nil {
		return fmt.Errorf("restack %s onto %s: %w", t.ID, tg.Onto, lerr)
	}
	if perr != nil || !ok {
		return perr
	}
	var ce *fanin.ConflictError
	if errors.As(rerr, &ce) {
		if t.Status != store.TaskBlocked {
			p, err := fanin.UnmovedParent(ctx, s.Store, s.Cfg, s.Paths.Root, t)
			if err != nil {
				return fmt.Errorf("restack %s onto %s conflicted at %s; telling whether a parent has yet to move failed: %w; the branch is unchanged, fix the cause and run `mill sync` again", t.ID, tg.Onto, ce.Step, err)
			}
			if p != "" {
				return s.waitRestack(ctx, t, fmt.Sprintf("waiting to restack: parent %s has not moved onto its new base yet (conflict at %s in %s)", p, ce.Step, strings.Join(ce.Files, ", ")))
			}
		}
		return s.w.BlockRestack(ctx, t, fmt.Sprintf("sync: restacking fan-in task onto %s (%s) conflicts at %s in %s; the branch is unchanged. %s",
			tg.Onto, strx.Short(tg.BaseSHA), ce.Step, strings.Join(ce.Files, ", "), conflictAdvice))
	}
	if rerr != nil {
		return fmt.Errorf("restack %s onto %s: %w", t.ID, tg.Onto, rerr)
	}
	oldStart := br.StartSHA
	if oldStart == "" {
		oldStart = br.BaseSHA
	}
	old := br
	br.Base, br.BaseSHA, br.StartSHA, br.HeadSHA = tg.Base, tg.BaseSHA, fr.StartSHA, fr.Head
	return s.finish(ctx, t, old, br, tg.Onto, oldStart)
}

// waitRestack records that the claimed fan-in task t waits to restack for reason, leaving its
// status and branch as they are, and reports it.
func (s *syncer) waitRestack(ctx context.Context, t store.Task, reason string) error {
	if err := s.w.Gone(ctx, t.ID); err != nil {
		return err
	}
	if err := s.Store.SetRestackWait(ctx, t.ID, reason); err != nil {
		if gerr := s.w.Gone(ctx, t.ID); gerr != nil {
			return gerr
		}
		return fmt.Errorf("%s: %w", t.ID, err)
	}
	s.res.Waiting = append(s.res.Waiting, Waiting{TaskID: t.ID, Reason: reason})
	s.w.Logf("%s: %s; the branch is unchanged, the next sync retries it", t.ID, reason)
	return nil
}

// rebase replays the net change of the task's own commits onto ontoSHA, re-gates and
// re-publishes it.
func (s *syncer) rebase(ctx context.Context, t store.Task, br store.Branch, onto, ontoSHA string, landed bool) error {
	// Another step of the pass may have landed it since it was read.
	if err := s.w.Gone(ctx, t.ID); err != nil {
		return err
	}
	if err := s.w.Activity(ctx, t.ID, "restack"); err != nil {
		return err
	}
	return s.move(ctx, t, br, onto, ontoSHA, landed)
}

// conflictAdvice ends the reason a restack conflict blocks a task with when no resolver runs.
const conflictAdvice = "Run `mill keep` or `mill run --retry-blocked` to resolve it"

// move moves the claimed task t onto ontoSHA with the restack engine, which runs the resolver
// on a conflict when there is a pipeline (Pipeline, or NewPipeline's) and blocks the task when
// the move fails. A moved task is settled as finish settles it.
func (s *syncer) move(ctx context.Context, t store.Task, br store.Branch, onto, ontoSHA string, landed bool) error {
	origin := s.ResolveOrigin
	if origin == "" {
		origin = store.OriginResolve
	}
	ro := restack.Options{Pipeline: s.Pipeline, Store: s.Store, Cfg: s.Cfg, Claims: s.w, Origin: origin}
	tg := restack.Target{Onto: onto, OntoSHA: ontoSHA, Landed: landed}
	var res restack.Result
	var noSlot bool
	var err error
	moved := false
	if s.Pipeline == nil && s.NewPipeline != nil {
		// Move without an agent first: only a move that stopped, left untouched, needs the pipeline.
		probe := ro
		probe.ReturnConflict = true
		res, err = restack.Move(ctx, probe, t, br, tg)
		if moved = err != nil || res.Conflict == nil; !moved {
			if ro.Pipeline, err = s.NewPipeline(); err != nil {
				return fmt.Errorf("%s: moving it onto %s needs the resolver, which cannot run: %w; the task is unchanged, fix the cause and run again", t.ID, onto, err)
			}
		}
	}
	if ro.Pipeline != nil {
		// The gate and the verifier check an agent's resolution; without a pipeline none runs.
		ro.Verify = true
		ro.Gate = func(ctx context.Context, t store.Task, br store.Branch) (gate.Result, error) {
			return publish.GateAtHead(ctx, s.w.PublishOptions(t.ID), t, br, "sync")
		}
	}
	if !moved {
		res, noSlot, err = restack.MoveWithSlot(ctx, ro, t, br, tg, s.TryAgent)
	}
	if err == nil && noSlot {
		s.res.Skipped = append(s.res.Skipped, Skipped{TaskID: t.ID, Reason: noAgentSlot})
		s.w.Logf("%s: skipped: %s", t.ID, noAgentSlot)
		return nil
	}
	if err != nil {
		return s.ops().MoveFailed(ctx, t, br, "restacking", onto, ontoSHA, err)
	}
	if res.Blocked {
		return nil // the engine blocked the task and said why
	}
	if res.UpToDate {
		// The branch already contains ontoSHA: record it as the task's base.
		if landed {
			br.Base = s.Cfg.BaseBranch
		}
		br.BaseSHA = ontoSHA
		if err := s.Store.SetBranchBase(ctx, br.TaskID, br.Base, br.BaseSHA); err != nil {
			return fmt.Errorf("%s already contains %s (%s) but recording it as its base failed: %w", t.ID, onto, strx.Short(ontoSHA), err)
		}
		if claimwork.FlakyHeld(t, br) {
			return nil // its gate was flaky at this head: not run again
		}
		return s.settle(ctx, t, br, onto, false)
	}
	// The engine recorded the branch and the task-restacked event.
	return s.restacked(ctx, t, res.Old, res.New, onto)
}

// noAgentSlot is why a restack that needs the resolver was left for the next check.
const noAgentSlot = "no agent slot is free (max_parallel) to resolve the restack conflict; it is moved at the next check"

// finish records a restacked branch (br, formerly old), re-gates and re-publishes it.
func (s *syncer) finish(ctx context.Context, t store.Task, old, br store.Branch, onto, oldStart string) error {
	oldHead, newHead, ontoSHA := old.HeadSHA, br.HeadSHA, br.BaseSHA
	if err := s.Store.SetBranchHead(ctx, br); err != nil {
		return fmt.Errorf("%s was restacked to %s but recording it failed: %w; reset %s to %s by hand or record the new head",
			t.ID, strx.Short(newHead), err, br.Name, strx.Short(oldHead))
	}
	goalID, _ := store.SplitTaskID(t.ID)
	if _, err := s.Store.AppendEvent(ctx, "task-restacked", goalID, t.ID,
		map[string]string{"onto": onto, "onto_sha": ontoSHA, "old_start": oldStart, "new_start": br.StartSHA, "old_head": oldHead, "new_head": newHead}); err != nil {
		return err
	}
	s.w.Logf("%s: restacked onto %s (%s), head %s -> %s", t.ID, onto, strx.Short(ontoSHA), strx.Short(oldHead), strx.Short(newHead))
	return s.restacked(ctx, t, old, br, onto)
}

// restacked reports the recorded restack of t (br, formerly old) and settles it.
func (s *syncer) restacked(ctx context.Context, t store.Task, old, br store.Branch, onto string) error {
	s.res.Restacked = append(s.res.Restacked, Restacked{TaskID: t.ID, Onto: onto, OntoSHA: br.BaseSHA, OldHead: old.HeadSHA, NewHead: br.HeadSHA})
	return s.settle(ctx, t, br, onto, true)
}

// settle checks a restacked task t at br's head: a task blocked by an earlier restack gets
// back the status it had, the gate is re-run and a published task is re-published. moved says
// the sync moved the branch to br's head (QueueGate queues only the gate of a moved branch).
func (s *syncer) settle(ctx context.Context, t store.Task, br store.Branch, onto string, moved bool) error {
	t, restored, err := s.ops().RestoreStatus(ctx, t)
	if err != nil {
		return err
	}
	if restored {
		s.res.Restored = append(s.res.Restored, Restored{TaskID: t.ID, Status: t.Status})
	}

	if s.step != nil {
		s.step.Defer(func(ctx, gctx context.Context) (bool, error) {
			ok, err := s.gateAndPublish(ctx, gctx, t, br, onto, moved)
			var gone *claimwork.GoneError
			if errors.As(err, &gone) && gone.TaskID == t.ID {
				// It landed while its gate or publish ran: nothing of it is left to check.
				return true, s.skipGone(err)
			}
			return ok, s.skipGone(err)
		})
		return nil
	}
	_, err = s.gateAndPublish(ctx, ctx, t, br, onto, moved)
	return s.skipGone(err)
}

// skipGone returns err, unless it says that a task landed or was dropped during the sync
// (claimwork.GoneError): that is not a failure, so the task is skipped with one line and nil
// returned. The task keeps the status it got.
func (s *syncer) skipGone(err error) error {
	var gone *claimwork.GoneError
	if !errors.As(err, &gone) {
		return err
	}
	s.w.Logf("%s: %s during the pass; skipped", gone.TaskID, gone.Status)
	return nil
}

// gateAndPublish re-runs the gate of restacked task t at br's head (with gctx, cancelled when
// a parent's gate fails) and re-publishes a published task. ok reports whether the gate
// passed, so that its children may be published. A task whose parent's gate failed is
// neither gated nor published: it is blocked for later syncs to retry. A task whose gate was
// flaky is held. The claim's move phase says what is being done and is cleared at the end.
func (s *syncer) gateAndPublish(ctx, gctx context.Context, t store.Task, br store.Branch, onto string, moved bool) (_ bool, err error) {
	defer func() {
		err = s.ops().ClearMovePhase(ctx, t.ID, err)
	}()
	newHead := br.HeadSHA
	// Another step of the pass may have landed it since it was restacked.
	if err := s.w.Gone(ctx, t.ID); err != nil {
		return false, err
	}
	// Its review may have merged since the sync's fetch: it is landed, not gated and re-published.
	if store.IsPublished(t.Status) {
		landed, err := s.landedMeanwhile(ctx, t.ID)
		if err != nil {
			return false, err
		}
		if landed {
			if s.step != nil {
				s.step.MarkStale()
			}
			return true, nil
		}
	}
	if s.QueueGate != nil && moved {
		// The parents' gates are queued first, so that QueueGate sees a parent that is about
		// to change.
		if s.step != nil {
			if _, err := s.step.WaitParents(ctx); err != nil {
				return false, err
			}
		}
		return true, s.QueueGate(ctx, t, br)
	}
	if err := s.w.Activity(ctx, t.ID, "waiting for gate"); err != nil {
		return false, err
	}
	if err := s.ops().SetMovePhase(ctx, t.ID, store.MovePhaseGating); err != nil {
		return false, err
	}
	// KP3: the gate is re-run, the verifier is not. The claim reads "waiting for gate" until
	// the gate holds a slot, then "gate".
	po := s.w.PublishOptions(t.ID)
	var actErr error
	po.GateActivity = func(step string) error {
		actErr = s.w.Activity(ctx, t.ID, step)
		return actErr
	}
	g, err := publish.GateAtHead(gctx, po, t, br, "sync")
	if actErr != nil {
		return false, actErr
	}
	parent, perr := FailedParent(ctx, s.step)
	if perr != nil {
		return false, errors.Join(perr, err)
	}
	if parent != "" {
		return false, s.w.BlockRestack(ctx, t, fmt.Sprintf("sync: not gated or re-published after restacking onto %s because the gate of its parent %s failed; every sync retries it once %s is green again",
			onto, parent, parent))
	}
	var flaky *publish.FlakyGateError
	if errors.As(err, &flaky) {
		return false, s.w.Hold(ctx, t, flaky)
	}
	if err != nil {
		return false, s.w.Block(ctx, t.ID, fmt.Sprintf("sync: the gate could not be re-run after the restack: %v", err))
	}
	if !g.Passed {
		if s.ReportRedGate {
			s.res.GateRed = append(s.res.GateRed, GateRed{TaskID: t.ID, Gate: g})
			s.w.Logf("%s: the gate failed after restacking onto %s; left for the fixer", t.ID, onto)
			return false, nil
		}
		return false, s.w.Block(ctx, t.ID, fmt.Sprintf("sync: the gate failed after restacking onto %s:\n%s", onto, publish.FailedCommands(g)))
	}
	br.GateSHA = newHead
	if err := s.Store.SetBranchGate(ctx, br.TaskID, br.GateSHA); err != nil {
		return false, fmt.Errorf("record the gate result of %s at %s: %w", t.ID, strx.Short(newHead), err)
	}

	if !store.IsPublished(t.Status) {
		return true, nil
	}
	return true, s.ops().Republish(ctx, t, s.republishing())
}

// republishing is how the syncer re-publishes a published task (RestackOps.Republish).
func (s *syncer) republishing() Republishing {
	return Republishing{Activity: "push", Serialize: s.serialize(),
		Failed: "re-publishing after the restack failed", WaitingAdvice: republishAdvice, PrevPRURL: s.prURL}
}

// republishAdvice is what to do about a re-publish waiting for its parent.
func republishAdvice(r publish.RepublishResult) string {
	parent := r.Parent
	if r.Restack {
		return "run `mill sync` again to restack it onto " + parent
	}
	if parent == "" {
		return "publish its dependencies, then run `mill sync`"
	}
	return fmt.Sprintf("publish %s with `mill review approve %s`, then run `mill sync`", parent, parent)
}

// prURL is the PR URL recorded for task id (its branch's pr_url); "" when none is or the task
// has no branch.
func (s *syncer) prURL(ctx context.Context, id string) (string, error) {
	br, err := s.Store.GetBranch(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the branch of %s to find its pull request: %w", id, err)
	}
	return br.PRURL, nil
}

// newSyncer is a syncer for o that records into res; step is the task's pipelined step, nil
// to run inline.
func newSyncer(o Options, res *Result, step *Step[*Result]) *syncer {
	s := &syncer{Options: o, upstream: o.Cfg.Remote + "/" + o.Cfg.BaseBranch, res: res, step: step}
	s.w = &claimwork.Worker{Store: o.Store, Claimer: o.Claimer, Out: o.Out,
		Cfg: o.Cfg, Paths: o.Paths, Host: o.Host, MaxParallelGates: o.MaxParallelGates, GateSlotPoll: o.GateSlotPoll,
		Who: "sync", Verb: "restacked",
		OnBusy:    func(id, doing string) { res.Busy = append(res.Busy, Busy{TaskID: id, Doing: doing}) },
		OnBlocked: func(id, reason string) { res.Blocked = append(res.Blocked, Blocked{TaskID: id, Reason: reason}) }}
	if step != nil {
		s.w.Step = step // not a nil *Step in a non-nil interface
	}
	// The queue drain and re-publishes land a merged parent, found with the sync's detection.
	s.w.LandParent = s.landParent
	s.w.DetectLanding = s.detectMerge
	return s
}

// ops are the shared restack helpers with the syncer's texts, reporting into its result.
func (s *syncer) ops() RestackOps {
	return RestackOps{Store: s.Store, Worker: s.w, Cfg: s.Cfg, Paths: s.Paths,
		Prefix: "sync:", MoveAdvice: ". " + conflictAdvice, LandPublished: s.landPublished,
		OnRepublished:    func(rp Republished) { s.res.Republished = append(s.res.Republished, rp) },
		OnNeedsRepublish: func(nr NeedsRepublish) { s.res.NeedsRepublish = append(s.res.NeedsRepublish, nr) }}
}

// serialize is how the publishes of a pipelined goal are serialized; nil when they are not.
func (s *syncer) serialize() func(func()) {
	if s.step != nil {
		return s.step.Serialize
	}
	return s.serial
}

// short abbreviates a commit SHA (strx.Short); the package's tests use it.
var short = strx.Short
