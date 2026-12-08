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
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/restack"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/waves"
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
	// LeaveFanIn leaves tasks with several dependencies to the caller (the keeper restacks
	// them with conflict handling). Off, a moved fan-in task is restacked and a conflict
	// blocks it.
	LeaveFanIn bool
	// Home is the user's home directory, used to find the worktree root when cleaning up
	// landed tasks; "" means the current user's.
	Home string
	// Claimer claims each task before the sync changes it; the zero value means
	// store.NewClaimer("sync").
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
	// ResolveOrigin is recorded on the attempts the resolver and the verifier make; ""
	// means store.OriginResolve.
	ResolveOrigin string
	// DrainQueue drains the approval queue (approvalq.Drain) after the landings and
	// restacks, so a queued child publishes in the sync that lands its parent. Off (the
	// keeper, which drains the queue in its own step), the queue is left alone.
	DrainQueue bool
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
	Commit string `json:"commit"` // the base-branch commit that contains it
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

// Restored is a task blocked by a restack conflict that got its status back.
type Restored struct {
	TaskID string `json:"task_id"`
	Status string `json:"status"` // verified or published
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
	Restored    []Restored `json:"restored"`
	GoalsLanded []string   `json:"goals_landed"`
	// GateRed lists restacked tasks whose gate failed; only filled when ReportRedGate is set.
	GateRed []GateRed `json:"gate_red,omitempty"`
	// Cleaned lists tasks landed in this sync that were cleaned up (clean_on_land);
	// NotCleaned lists the cleanup steps that were skipped or failed.
	Cleaned    []Cleaned    `json:"cleaned"`
	NotCleaned []NotCleaned `json:"not_cleaned"`
	// Busy lists tasks left unchanged because they are being worked on; run sync again later.
	Busy []Busy `json:"busy"`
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
}

// add appends the lists of o to r.
func (r *Result) add(o *Result) {
	r.Landed = append(r.Landed, o.Landed...)
	r.Restacked = append(r.Restacked, o.Restacked...)
	r.Republished = append(r.Republished, o.Republished...)
	r.NeedsRepublish = append(r.NeedsRepublish, o.NeedsRepublish...)
	r.Blocked = append(r.Blocked, o.Blocked...)
	r.Restored = append(r.Restored, o.Restored...)
	r.GoalsLanded = append(r.GoalsLanded, o.GoalsLanded...)
	r.GateRed = append(r.GateRed, o.GateRed...)
	r.Cleaned = append(r.Cleaned, o.Cleaned...)
	r.NotCleaned = append(r.NotCleaned, o.NotCleaned...)
	r.Busy = append(r.Busy, o.Busy...)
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
		Landed: []Landed{}, Restacked: []Restacked{}, Republished: []Republished{}, NeedsRepublish: []NeedsRepublish{}, Blocked: []Blocked{}, Restored: []Restored{},
		GoalsLanded: []string{}, Cleaned: []Cleaned{}, NotCleaned: []NotCleaned{}, Busy: []Busy{}, CI: []cistatus.Change{},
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
		return res, fmt.Errorf("remote %q is not configured in git; add it with `git remote add %s <url>` or set `remote` in %s to an existing remote",
			o.Cfg.Remote, o.Cfg.Remote, o.Paths.Config)
	}
	if err := gitx.Fetch(ctx, root, o.Cfg.Remote); err != nil {
		return res, fmt.Errorf("fetch %s: %w", o.Cfg.Remote, err)
	}
	s := newSyncer(o, &res, nil)
	tip, err := gitx.RevParse(ctx, root, "refs/remotes/"+s.upstream)
	if err != nil {
		return res, fmt.Errorf("remote %s has no branch %s, so merges cannot be detected; push %s to %s first",
			o.Cfg.Remote, o.Cfg.BaseBranch, o.Cfg.BaseBranch, o.Cfg.Remote)
	}
	res.BaseSHA = tip

	if err := s.detect(ctx); err != nil {
		return res, err
	}
	goals, err := o.Store.ListGoals(ctx)
	if err != nil {
		return res, err
	}
	for _, g := range goals {
		if err := s.restackGoal(ctx, g); err != nil {
			return res, err
		}
	}
	for _, g := range goals {
		if err := s.landGoal(ctx, g); err != nil {
			return res, err
		}
	}
	if o.DrainQueue {
		// After the landings and restacks, so a child whose parent landed in this sync
		// publishes now.
		q, err := approvalq.Drain(ctx, approvalq.Options{Store: o.Store, Cfg: o.Cfg, Worker: s.w, Out: o.Out})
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
	if err != nil {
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
	return res, s.settle(ctx, t, br, onto)
}

// cleanLanded removes what the tasks landed in this sync leave behind, as clean_on_land says.
// A dirty worktree is kept; failures are reported in the result and never stop the sync.
func (s *syncer) cleanLanded(ctx context.Context) {
	mode := s.Cfg.CleanOnLand
	if mode == "off" {
		return
	}
	var candidates []string
	for _, l := range s.res.Landed {
		candidates = append(candidates, l.TaskID)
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

// landedDependents finds, for the landed tasks in landedNow and for earlier landed tasks whose
// branch still exists, the tasks that keep the branch alive: a dependent that is busy or
// still has the branch as its recorded base. It returns those tasks by landed task, and the
// earlier landed tasks (not in landedNow) that still have a branch to clean up.
func (s *syncer) landedDependents(ctx context.Context, landedNow []string) (map[string][]string, []string, error) {
	now := map[string]bool{}
	for _, id := range landedNow {
		now[id] = true
	}
	busy := map[string]bool{}
	for _, b := range s.res.Busy {
		busy[b.TaskID] = true
	}
	goals, err := s.Store.ListGoals(ctx)
	if err != nil {
		return nil, nil, err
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
				if gitx.BranchExists(ctx, s.Paths.Root, lb.Name) {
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
				tb, err := s.Store.GetBranch(ctx, t.ID)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return nil, nil, fmt.Errorf("task %s: load its branch: %w", t.ID, err)
				}
				if t.Status == store.TaskRunning || busy[t.ID] || (err == nil && tb.Base == db.Name) {
					if !now[d] && !gitx.BranchExists(ctx, s.Paths.Root, db.Name) {
						continue
					}
					holders[d] = append(holders[d], t.ID)
				}
				if !now[d] && !seen[d] && gitx.BranchExists(ctx, s.Paths.Root, db.Name) {
					seen[d] = true
					extra = append(extra, d)
				}
			}
		}
	}
	return holders, extra, nil
}

// detect marks every published task that reached the base branch as landed (GT6), every
// blocked task whose earlier published commit reached it, and every verified task whose branch
// was merged into it without being published.
func (s *syncer) detect(ctx context.Context) error {
	if err := s.detectPublished(ctx); err != nil {
		return err
	}
	return s.detectMerged(ctx)
}

func (s *syncer) detectPublished(ctx context.Context) error {
	pub, err := s.Store.TaskSummaries(ctx, store.TaskPublished)
	if err != nil {
		return err
	}
	for _, ts := range pub {
		br, err := s.Store.GetBranch(ctx, ts.ID)
		if err != nil {
			return fmt.Errorf("task %s is published but its branch cannot be loaded: %w", ts.ID, err)
		}
		method, commit, err := s.publishedLanding(ctx, ts.ID, br)
		if err != nil {
			return err
		}
		if method == "" {
			continue
		}
		err = s.w.WithClaim(ctx, ts.ID, store.TaskPublished, func() error {
			return s.land(ctx, ts.ID, method, commit, map[string]string{"published_sha": br.PublishedSHA})
		})
		if err != nil {
			return err
		}
	}
	return s.detectBlockedPublished(ctx)
}

// detectBlockedPublished marks blocked tasks landed whose earlier published commit reached the
// base branch, for example after a failed re-publish blocked the task. Blocked tasks without a
// branch or that were never published are left alone.
func (s *syncer) detectBlockedPublished(ctx context.Context) error {
	blocked, err := s.Store.TaskSummaries(ctx, store.TaskBlocked)
	if err != nil {
		return err
	}
	for _, ts := range blocked {
		br, err := s.Store.GetBranch(ctx, ts.ID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("task %s is blocked but its branch cannot be loaded: %w", ts.ID, err)
		}
		if br.PublishedSHA == "" {
			continue
		}
		method, commit, err := s.landedBy(ctx, ts.ID, br.PublishedSHA)
		if err != nil {
			return fmt.Errorf("merge detection for %s: %w", ts.ID, err)
		}
		if method == "" {
			continue
		}
		err = s.w.WithClaim(ctx, ts.ID, store.TaskBlocked, func() error {
			return s.land(ctx, ts.ID, method, commit, map[string]string{"published_sha": br.PublishedSHA})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// detectMerged marks verified tasks landed whose branch head is already in the base branch:
// someone merged the branch itself instead of a published review.
func (s *syncer) detectMerged(ctx context.Context) error {
	ver, err := s.Store.TaskSummaries(ctx, store.TaskVerified)
	if err != nil {
		return err
	}
	for _, ts := range ver {
		br, err := s.Store.GetBranch(ctx, ts.ID)
		if err != nil {
			return fmt.Errorf("task %s is verified but its branch cannot be loaded: %w", ts.ID, err)
		}
		method, commit, err := s.mergedLanding(ctx, ts.ID, br)
		if err != nil {
			return err
		}
		if method == "" {
			continue
		}
		err = s.w.WithClaim(ctx, ts.ID, store.TaskVerified, func() error {
			return s.land(ctx, ts.ID, method, commit, map[string]string{"head_sha": br.HeadSHA})
		})
		if err != nil {
			return err
		}
	}
	return nil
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

// land records a task as landed in commit and reports it.
func (s *syncer) land(ctx context.Context, id, method, commit string, data map[string]string) error {
	if err := s.Store.SetTaskStatus(ctx, id, store.TaskLanded, "", ""); err != nil {
		return fmt.Errorf("%s landed in %s but recording it failed: %w", id, claimwork.Short(commit), err)
	}
	data["method"], data["commit"], data["upstream"] = method, commit, s.upstream
	goalID, _ := store.SplitTaskID(id)
	if _, err := s.Store.AppendEvent(ctx, "task-landed", goalID, id, data); err != nil {
		return fmt.Errorf("%s landed in %s but recording the event failed: %w", id, claimwork.Short(commit), err)
	}
	s.res.Landed = append(s.res.Landed, Landed{TaskID: id, Method: method, Commit: commit})
	s.w.Logf("%s: landed in %s (%s)", id, claimwork.Short(commit), method)
	return nil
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
			return "", "", fmt.Errorf("git cherry says %s has the patch of %s, but no commit with that patch was found", s.upstream, claimwork.Short(published))
		}
		return MethodPatch, c, nil
	}
	c, ok, err := gitx.FindTrailer(ctx, root, s.upstream, "Mill-Task: "+id)
	if err != nil {
		return "", "", err
	}
	if ok {
		return MethodTrailer, c, nil
	}
	return "", "", nil
}

// restackGoal walks a goal's tasks parents first and restacks the ones whose base moved.
func (s *syncer) restackGoal(ctx context.Context, g store.Goal) error {
	tasks, err := s.Store.GoalTasks(ctx, g.ID)
	if err != nil {
		return err
	}
	if len(tasks) == 0 {
		return nil
	}
	byID := map[string]store.Task{}
	for _, t := range tasks {
		byID[t.ID] = t
	}
	var order []string
	var pl plan.Plan
	if err := json.Unmarshal(g.Plan, &pl); err != nil {
		return fmt.Errorf("goal %s has an unreadable plan: %w", g.ID, err)
	}
	locals, err := pl.Order()
	if err != nil {
		return fmt.Errorf("goal %s plan: %w", g.ID, err)
	}
	for _, l := range locals {
		if _, ok := byID[store.TaskID(g.ID, l)]; ok {
			order = append(order, store.TaskID(g.ID, l))
		}
	}
	// Each task is restacked in order; its gate and publish run in the background while the
	// next one is restacked. Results and progress are handed back in stack order.
	st := NewStack[*Result]()
	emit := func(p *Step[*Result]) {
		s.res.add(p.Res)
		if s.Out != nil && p.Out.Len() > 0 {
			s.Out.Write(p.Out.Bytes())
		}
	}
	err = s.restackSteps(ctx, order, st, emit)
	return errors.Join(err, st.Drain(true, emit))
}

// restackSteps restacks the tasks in order, one step of st each.
func (s *syncer) restackSteps(ctx context.Context, order []string, st *Stack[*Result], emit func(*Step[*Result])) error {
	for _, id := range order {
		if err := st.Drain(false, emit); err != nil {
			return err
		}
		// Reload: an earlier step may have changed it.
		t, err := s.Store.GetTask(ctx, id)
		if err != nil {
			return err
		}
		// A task blocked by a restack conflict is retried: the cause may be gone.
		if t.Status != store.TaskRunning && t.Status != store.TaskVerified && t.Status != store.TaskPublished && !claimwork.RestackBlocked(t) {
			continue
		}
		deps, err := s.Store.TaskDeps(ctx, id)
		if err != nil {
			return err
		}
		p := st.Add(id, deps, &Result{})
		// The step writes its progress to its own buffer, handed back in stack order by emit;
		// the worker must get the same writer, so set it before building the syncer.
		so := s.Options
		so.Out = &p.Out
		ts := newSyncer(so, p.Res, p)
		if t.Status == store.TaskRunning {
			err = ts.noteBusyRestack(ctx, t)
		} else {
			err = ts.skipGone(ts.restack(ctx, t))
		}
		p.Finish()
		if err != nil {
			return err
		}
	}
	return nil
}

// noteBusyRestack lists running task t in Result.Busy when it sits on the branch of a landed
// dependency, so a restack is due that a running task cannot take. It never changes t.
func (s *syncer) noteBusyRestack(ctx context.Context, t store.Task) error {
	deps, err := s.Store.TaskDeps(ctx, t.ID)
	if err != nil || len(deps) != 1 {
		return err
	}
	dt, err := s.Store.GetTask(ctx, deps[0])
	if err != nil || dt.Status != store.TaskLanded {
		return err
	}
	br, err := s.Store.GetBranch(ctx, t.ID)
	if err != nil {
		return fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", t.ID, t.Status, err)
	}
	db, err := s.Store.GetBranch(ctx, dt.ID)
	if err != nil {
		return fmt.Errorf("dependency %s of %s has no branch: %w", dt.ID, t.ID, err)
	}
	if br.Base != db.Name {
		return nil // already moved off the dependency's branch
	}
	return s.w.WithClaim(ctx, t.ID, t.Status, func() error { return nil })
}

// restack rebases one task when its dependency landed or moved (KP2), re-runs the gate (KP3)
// and re-publishes it if it was published. A task blocked by an earlier restack conflict is
// restacked again and, on success, gets back the status it had.
func (s *syncer) restack(ctx context.Context, t store.Task) error {
	deps, err := s.Store.TaskDeps(ctx, t.ID)
	if err != nil {
		return err
	}
	if len(deps) == 0 && !claimwork.RestackBlocked(t) {
		return nil
	}
	br, err := s.Store.GetBranch(ctx, t.ID)
	if err != nil {
		return fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", t.ID, t.Status, err)
	}
	if len(deps) == 0 {
		return s.retryOntoBase(ctx, t, br)
	}
	if len(deps) > 1 {
		// A restack-blocked fan-in task is retried here even when the caller restacks fan-in
		// tasks itself: the caller only looks at verified and published tasks.
		if s.LeaveFanIn && !claimwork.RestackBlocked(t) {
			return nil
		}
		return s.restackFanIn(ctx, t, br)
	}
	dep := deps[0]
	dt, err := s.Store.GetTask(ctx, dep)
	if err != nil {
		return err
	}
	db, err := s.Store.GetBranch(ctx, dep)
	if err != nil {
		return fmt.Errorf("dependency %s of %s has no branch: %w", dep, t.ID, err)
	}
	var onto, ontoSHA string
	landed := false
	switch {
	case dt.Status == store.TaskLanded:
		if t.Status == store.TaskPublished {
			_, parentRef, ok, err := MergedIntoLandedParent(ctx, s.Store, s.Paths.Root, s.Cfg.Remote, t, br)
			if err != nil {
				return fmt.Errorf("check where the review of %s was merged: %w", t.ID, err)
			}
			if ok {
				// Its review sits on a branch that already landed: restacking and pushing
				// it would publish changes the review already carried. Wait for a human.
				return s.w.WithClaim(ctx, t.ID, t.Status, func() error {
					return s.w.Block(ctx, t.ID, MergedIntoLandedParentReason(t.ID, parentRef, s.Cfg.BaseBranch))
				})
			}
		}
		if br.Base != db.Name {
			if claimwork.RestackBlocked(t) {
				// Blocked restacking onto the base branch (the keeper's restack).
				return s.retryOntoBase(ctx, t, br)
			}
			return nil // already moved off the dependency's branch
		}
		onto, landed = s.Cfg.BaseBranch, true
		if ontoSHA, err = gitx.RevParse(ctx, s.Paths.Root, "refs/remotes/"+s.upstream); err != nil {
			return err
		}
	case store.Done(dt.Status):
		if db.HeadSHA == "" {
			return nil
		}
		if db.HeadSHA == br.BaseSHA {
			if claimwork.RestackBlocked(t) {
				// The dependency is back where the task starts: nothing to restack.
				return s.w.WithClaim(ctx, t.ID, t.Status, func() error { return s.settle(ctx, t, br, db.Name) })
			}
			// Already on the dependency's head; a published task restacked earlier may
			// still wait for its re-publish, which needs the dependency's own re-publish.
			if s.step != nil {
				if _, err := s.step.WaitParents(ctx); err != nil {
					return err
				}
				if dt, err = s.Store.GetTask(ctx, dep); err != nil {
					return err
				}
				if db, err = s.Store.GetBranch(ctx, dep); err != nil {
					return fmt.Errorf("dependency %s of %s has no branch: %w", dep, t.ID, err)
				}
			}
			return s.republishIfStale(ctx, t, br, dt, db)
		}
		onto, ontoSHA = db.Name, db.HeadSHA
	default:
		return nil // the dependency is being reworked; wait for it
	}
	return s.w.WithClaim(ctx, t.ID, t.Status, func() error { return s.rebase(ctx, t, br, onto, ontoSHA, landed) })
}

// retryOntoBase retries the restack of a restack-blocked task that sits on the base branch:
// it is restacked onto the remote base branch unless it already contains it.
func (s *syncer) retryOntoBase(ctx context.Context, t store.Task, br store.Branch) error {
	tip, err := gitx.RevParse(ctx, s.Paths.Root, "refs/remotes/"+s.upstream)
	if err != nil {
		return err
	}
	if br.HeadSHA == "" {
		return nil
	}
	in, err := gitx.IsAncestor(ctx, s.Paths.Root, tip, br.HeadSHA)
	if err != nil {
		return fmt.Errorf("compare %s with %s: %w", t.ID, s.upstream, err)
	}
	if in {
		return s.w.WithClaim(ctx, t.ID, t.Status, func() error { return s.settle(ctx, t, br, s.Cfg.BaseBranch) })
	}
	return s.w.WithClaim(ctx, t.ID, t.Status, func() error { return s.rebase(ctx, t, br, s.Cfg.BaseBranch, tip, false) })
}

// restackFanIn restacks a fan-in task whose dependencies moved or landed onto its deepest
// parent, merging the others again. Conflicts are not resolved: they block the task and leave
// its branch unchanged.
func (s *syncer) restackFanIn(ctx context.Context, t store.Task, br store.Branch) error {
	tg, err := fanin.Plan(ctx, s.Store, s.Cfg, s.Paths.Root, t)
	if err != nil {
		return err
	}
	if tg.Wait != "" || br.HeadSHA == "" {
		return nil
	}
	moved, err := tg.Moved(ctx, s.Paths.Root, br)
	if err != nil {
		return fmt.Errorf("compare fan-in task %s with its dependencies: %w", t.ID, err)
	}
	if !moved {
		if claimwork.RestackBlocked(t) {
			// The dependencies are back where the task starts: nothing to restack.
			return s.w.WithClaim(ctx, t.ID, t.Status, func() error { return s.settle(ctx, t, br, tg.Onto) })
		}
		return nil
	}
	return s.w.WithClaim(ctx, t.ID, t.Status, func() error { return s.restackFanInClaimed(ctx, t, br, tg) })
}

// restackFanInClaimed restacks the claimed fan-in task t onto tg.
func (s *syncer) restackFanInClaimed(ctx context.Context, t store.Task, br store.Branch, tg fanin.Target) error {
	if err := s.w.Activity(ctx, t.ID, "restack"); err != nil {
		return err
	}
	// The body records its outcome: an error LockWorktree returns is the lock's.
	var ok bool
	var fr fanin.Result
	var perr, err error
	if lerr := claimwork.LockWorktree(ctx, br.Worktree, br.Name, func(lctx context.Context) error {
		if ok, perr = s.w.Preflight(lctx, t, br, tg.Onto); perr != nil || !ok {
			return nil
		}
		fr, err = fanin.Restack(lctx, fanin.Options{Branch: br, Target: tg})
		return nil
	}); lerr != nil {
		return fmt.Errorf("restack %s onto %s: %w", t.ID, tg.Onto, lerr)
	}
	if perr != nil || !ok {
		return perr
	}
	var ce *fanin.ConflictError
	if errors.As(err, &ce) {
		return s.w.BlockRestack(ctx, t, fmt.Sprintf("sync: restacking fan-in task onto %s (%s) conflicts at %s in %s; the branch is unchanged. %s",
			tg.Onto, claimwork.Short(tg.BaseSHA), ce.Step, strings.Join(ce.Files, ", "), conflictAdvice))
	}
	if err != nil {
		return fmt.Errorf("restack %s onto %s: %w", t.ID, tg.Onto, err)
	}
	oldStart := br.StartSHA
	if oldStart == "" {
		oldStart = br.BaseSHA
	}
	old := br
	br.Base, br.BaseSHA, br.StartSHA, br.HeadSHA = tg.Base, tg.BaseSHA, fr.StartSHA, fr.Head
	return s.finish(ctx, t, old, br, tg.Onto, oldStart)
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
	if s.Pipeline != nil {
		return s.move(ctx, t, br, onto, ontoSHA, landed)
	}
	oldStart := br.StartSHA
	if oldStart == "" {
		oldStart = br.BaseSHA
	}
	// The body records its outcome: an error LockWorktree returns is the lock's.
	var ok bool
	var newHead string
	var perr, err error
	if lerr := claimwork.LockWorktree(ctx, br.Worktree, br.Name, func(lctx context.Context) error {
		if ok, perr = s.w.Preflight(lctx, t, br, onto); perr != nil || !ok {
			return nil
		}
		newHead, err = gitx.ReplayOnto(lctx, br.Worktree, t.ID, ontoSHA, oldStart)
		return nil
	}); lerr != nil {
		return fmt.Errorf("restack %s onto %s: %w", t.ID, onto, lerr)
	}
	if perr != nil || !ok {
		return perr
	}
	var ce *gitx.RebaseConflictError
	if errors.As(err, &ce) {
		return s.w.BlockRestack(ctx, t, fmt.Sprintf("sync: restacking onto %s (%s) conflicts in %s; the branch is unchanged. %s",
			onto, claimwork.Short(ontoSHA), strings.Join(ce.Files, ", "), conflictAdvice))
	}
	if err != nil {
		return fmt.Errorf("restack %s onto %s: %w", t.ID, onto, err)
	}

	old := br
	if landed {
		br.Base = s.Cfg.BaseBranch
	}
	br.BaseSHA, br.StartSHA, br.HeadSHA = ontoSHA, ontoSHA, newHead
	return s.finish(ctx, t, old, br, onto, oldStart)
}

// conflictAdvice ends the reason a restack conflict blocks a task with when no resolver runs.
const conflictAdvice = "Run `mill keep` or `mill run --retry-blocked` to resolve it"

// move moves the claimed task t onto ontoSHA with the restack engine, which runs the resolver
// on a conflict and blocks the task when the move fails. A moved task is settled as finish
// settles it.
func (s *syncer) move(ctx context.Context, t store.Task, br store.Branch, onto, ontoSHA string, landed bool) error {
	origin := s.ResolveOrigin
	if origin == "" {
		origin = store.OriginResolve
	}
	ro := restack.Options{Pipeline: s.Pipeline, Store: s.Store, Cfg: s.Cfg, Claims: s.w, Origin: origin, Verify: true,
		Gate: func(ctx context.Context, t store.Task, br store.Branch) (gate.Result, error) {
			return publish.GateAtHead(ctx, s.w.PublishOptions(t.ID), t, br, "sync")
		}}
	res, err := restack.Move(ctx, ro, t, br, restack.Target{Onto: onto, OntoSHA: ontoSHA, Landed: landed})
	if err != nil {
		return s.moveFailed(ctx, t, br, onto, ontoSHA, err)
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
		if err := s.Store.SaveBranch(ctx, br); err != nil {
			return fmt.Errorf("%s already contains %s (%s) but recording it as its base failed: %w", t.ID, onto, claimwork.Short(ontoSHA), err)
		}
		return s.settle(ctx, t, br, onto)
	}
	// The engine recorded the branch and the task-restacked event.
	return s.restacked(ctx, t, res.Old, res.New, onto)
}

// moveFailed handles a restack.Move of t that returned err (for example, the resolver agent
// could not run). When the branch is verifiably back at its old head, the task is blocked with
// err as the reason, so the rest of the sync goes on; otherwise err is returned.
func (s *syncer) moveFailed(ctx context.Context, t store.Task, br store.Branch, onto, ontoSHA string, err error) error {
	if ctx.Err() != nil || !s.unchanged(ctx, br) {
		return err
	}
	return s.w.BlockRestack(ctx, t, fmt.Sprintf("sync: restacking onto %s (%s) failed: %v; the branch is unchanged. %s",
		onto, claimwork.Short(ontoSHA), err, conflictAdvice))
}

// unchanged reports whether br's worktree is clean on br.Name at br.HeadSHA, with no rebase
// in progress (a rebase detaches HEAD from the branch).
func (s *syncer) unchanged(ctx context.Context, br store.Branch) bool {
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

// finish records a restacked branch (br, formerly old), re-gates and re-publishes it.
func (s *syncer) finish(ctx context.Context, t store.Task, old, br store.Branch, onto, oldStart string) error {
	oldHead, newHead, ontoSHA := old.HeadSHA, br.HeadSHA, br.BaseSHA
	if err := s.Store.SaveBranch(ctx, br); err != nil {
		return fmt.Errorf("%s was restacked to %s but recording it failed: %w; reset %s to %s by hand or record the new head",
			t.ID, claimwork.Short(newHead), err, br.Name, claimwork.Short(oldHead))
	}
	goalID, _ := store.SplitTaskID(t.ID)
	if _, err := s.Store.AppendEvent(ctx, "task-restacked", goalID, t.ID,
		map[string]string{"onto": onto, "onto_sha": ontoSHA, "old_start": oldStart, "new_start": br.StartSHA, "old_head": oldHead, "new_head": newHead}); err != nil {
		return err
	}
	s.w.Logf("%s: restacked onto %s (%s), head %s -> %s", t.ID, onto, claimwork.Short(ontoSHA), claimwork.Short(oldHead), claimwork.Short(newHead))
	return s.restacked(ctx, t, old, br, onto)
}

// restacked reports the recorded restack of t (br, formerly old) and settles it.
func (s *syncer) restacked(ctx context.Context, t store.Task, old, br store.Branch, onto string) error {
	s.res.Restacked = append(s.res.Restacked, Restacked{TaskID: t.ID, Onto: onto, OntoSHA: br.BaseSHA, OldHead: old.HeadSHA, NewHead: br.HeadSHA})
	return s.settle(ctx, t, br, onto)
}

// settle checks a restacked task t at br's head: a task blocked by an earlier restack gets
// back the status it had, the gate is re-run and a published task is re-published.
func (s *syncer) settle(ctx context.Context, t store.Task, br store.Branch, onto string) error {
	if claimwork.RestackBlocked(t) {
		from := t.RestackBlockedFrom
		if err := s.Store.SetTaskStatus(ctx, t.ID, from, "", ""); err != nil {
			return fmt.Errorf("%s was restacked but restoring its status %s failed: %w", t.ID, from, err)
		}
		t.Status, t.Reason, t.RestackBlockedFrom = from, "", ""
		s.res.Restored = append(s.res.Restored, Restored{TaskID: t.ID, Status: from})
		s.w.Logf("%s: restack succeeded; %s again", t.ID, from)
	}

	if s.step != nil {
		s.step.Defer(func(ctx, gctx context.Context) (bool, error) {
			ok, err := s.gateAndPublish(ctx, gctx, t, br, onto)
			var gone *claimwork.GoneError
			if errors.As(err, &gone) && gone.TaskID == t.ID {
				// It landed while its gate or publish ran: nothing of it is left to check.
				return true, s.skipGone(err)
			}
			return ok, s.skipGone(err)
		})
		return nil
	}
	_, err := s.gateAndPublish(ctx, ctx, t, br, onto)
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

// failedParent waits for the parents restacked in the same goal and returns the first whose
// gate failed, "" when none did (or the task is not pipelined).
func (s *syncer) failedParent(ctx context.Context) (string, error) {
	if s.step == nil {
		return "", nil
	}
	return s.step.WaitParents(ctx)
}

// gateAndPublish re-runs the gate of restacked task t at br's head (with gctx, cancelled when
// a parent's gate fails) and re-publishes a published task. ok reports whether the gate
// passed, so that its children may be published. A task whose parent's gate failed is
// neither gated nor published: it is blocked for later syncs to retry.
func (s *syncer) gateAndPublish(ctx, gctx context.Context, t store.Task, br store.Branch, onto string) (bool, error) {
	newHead := br.HeadSHA
	// Another step of the pass may have landed it since it was restacked.
	if err := s.w.Gone(ctx, t.ID); err != nil {
		return false, err
	}
	if err := s.w.Activity(ctx, t.ID, "waiting for gate"); err != nil {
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
	parent, perr := s.failedParent(ctx)
	if perr != nil {
		return false, errors.Join(perr, err)
	}
	if parent != "" {
		return false, s.w.BlockRestack(ctx, t, fmt.Sprintf("sync: not gated or re-published after restacking onto %s because the gate of its parent %s failed; every sync retries it once %s is green again",
			onto, parent, parent))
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
	if err := s.Store.SaveBranch(ctx, br); err != nil {
		return false, fmt.Errorf("record the gate result of %s at %s: %w", t.ID, claimwork.Short(newHead), err)
	}

	if t.Status != store.TaskPublished {
		return true, nil
	}
	return true, s.republish(ctx, t)
}

// republishIfStale re-publishes a published task whose published commit no longer matches its
// branch head or its published parent: a restack whose re-publish waited for the parent.
func (s *syncer) republishIfStale(ctx context.Context, t store.Task, br store.Branch, dt store.Task, db store.Branch) error {
	if t.Status != store.TaskPublished || br.PublishedSHA == "" {
		return nil
	}
	root := s.Paths.Root
	stale := false
	if dt.Status == store.TaskPublished && db.PublishedSHA != "" {
		parent, err := gitx.RevParse(ctx, root, br.PublishedSHA+"^")
		if err != nil {
			return fmt.Errorf("read the parent of %s's published commit %s: %w", t.ID, claimwork.Short(br.PublishedSHA), err)
		}
		stale = parent != db.PublishedSHA
	}
	if !stale {
		pubTree, err := gitx.TreeOf(ctx, root, br.PublishedSHA)
		if err != nil {
			return err
		}
		headTree, err := gitx.TreeOf(ctx, root, br.HeadSHA)
		if err != nil {
			return err
		}
		stale = pubTree != headTree
	}
	if !stale {
		return nil
	}
	return s.w.WithClaim(ctx, t.ID, t.Status, func() error { return s.republish(ctx, t) })
}

// republish pushes a published task again. A refusal by the dependency rule leaves it
// published and reports it as waiting for its parent; any other failure blocks it.
func (s *syncer) republish(ctx context.Context, t store.Task) error {
	// Never push onto the review branch of a task that landed since it was read.
	if err := s.w.Gone(ctx, t.ID); err != nil {
		return err
	}
	if err := s.w.Activity(ctx, t.ID, "push"); err != nil {
		return err
	}
	// Never publish into a parent branch merged or deleted since the sync fetched.
	handled, forge, err := s.guardParents(ctx, t)
	if err != nil || handled {
		return err
	}
	evs, err := s.Store.TaskEvents(ctx, t.ID)
	if err != nil {
		return fmt.Errorf("read the events of %s to find its pull request: %w", t.ID, err)
	}
	prevURL, err := waves.HookPRURL(evs)
	if err != nil {
		return fmt.Errorf("find the pull request of %s: %w", t.ID, err)
	}
	po := s.w.PublishOptions(t.ID)
	po.Out = nil // the result reports the publish itself
	if !forge {
		po.LandParent = nil // the status hook does not answer forge queries: the git check decided
	}
	r := publish.Republish(ctx, po, s.serialize())
	pr, err := r.Result, r.Err
	if r.Outcome == publish.WaitingForParent {
		parent := r.Parent
		next := fmt.Sprintf("publish %s with `mill review approve %s`, then run `mill sync`", parent, parent)
		if parent == "" {
			next = "publish its dependencies, then run `mill sync`"
		}
		if r.Restack {
			next = "run `mill sync` again to restack it onto " + parent
		}
		s.res.NeedsRepublish = append(s.res.NeedsRepublish, NeedsRepublish{TaskID: t.ID, After: parent, Reason: err.Error()})
		s.w.Logf("%s: not re-published yet: %v; %s", t.ID, err, next)
		return nil
	}
	var de *publish.BranchDeletedError
	if r.Outcome != publish.Published && errors.As(err, &de) {
		return s.deletedReviewBranch(ctx, t, err)
	}
	if r.Outcome != publish.Published {
		return s.w.Block(ctx, t.ID, fmt.Sprintf("sync: re-publishing after the restack failed: %v", err))
	}
	rp := Republished{TaskID: t.ID, Ref: pr.Ref, SHA: pr.SHA, Parent: pr.Parent}
	if prevURL != "" && pr.PRURL != "" && pr.PRURL != prevURL {
		rp.PRURL, rp.PrevPRURL = pr.PRURL, prevURL
	}
	s.res.Republished = append(s.res.Republished, rp)
	if rp.PRURL != "" {
		s.w.Logf("%s: republished %s at %s (parent %s); the hook opened a new pull request %s (was %s)", t.ID, pr.Ref, claimwork.Short(pr.SHA), claimwork.Short(pr.Parent), rp.PRURL, rp.PrevPRURL)
	} else {
		s.w.Logf("%s: republished %s at %s (parent %s)", t.ID, pr.Ref, claimwork.Short(pr.SHA), claimwork.Short(pr.Parent))
	}
	publish.PrintHookReport(s.Out, os.Stderr, pr)
	return nil
}

// deletedReviewBranch handles a re-publish of t that failed with pubErr because its review
// branch was deleted: t is marked landed when its published commit reached the base branch,
// blocked with the reason when its review was merged into a landed parent's branch, and
// blocked with pubErr otherwise.
func (s *syncer) deletedReviewBranch(ctx context.Context, t store.Task, pubErr error) error {
	br, err := s.Store.GetBranch(ctx, t.ID)
	if err != nil {
		return fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", t.ID, t.Status, err)
	}
	if br.PublishedSHA != "" {
		method, commit, err := s.landedBy(ctx, t.ID, br.PublishedSHA)
		if err != nil {
			return fmt.Errorf("merge detection for %s: %w", t.ID, err)
		}
		if method != "" {
			return s.land(ctx, t.ID, method, commit, map[string]string{"published_sha": br.PublishedSHA})
		}
	}
	_, parentRef, ok, err := MergedIntoLandedParent(ctx, s.Store, s.Paths.Root, s.Cfg.Remote, t, br)
	if err != nil {
		return fmt.Errorf("check where the review of %s was merged: %w", t.ID, err)
	}
	if ok {
		return s.w.Block(ctx, t.ID, MergedIntoLandedParentReason(t.ID, parentRef, s.Cfg.BaseBranch))
	}
	return s.w.Block(ctx, t.ID, fmt.Sprintf("sync: re-publishing after the restack failed: %v", pubErr))
}

// landGoal marks a goal landed when every one of its tasks has landed or been dropped, and at
// least one has landed.
func (s *syncer) landGoal(ctx context.Context, g store.Goal) error {
	if g.Status == store.GoalLanded || g.Status == store.GoalDraft {
		return nil
	}
	tasks, err := s.Store.GoalTasks(ctx, g.ID)
	if err != nil {
		return err
	}
	if len(tasks) == 0 {
		return nil
	}
	landed := false
	for _, t := range tasks {
		if !store.Finished(t.Status) {
			return nil
		}
		landed = landed || t.Status == store.TaskLanded
	}
	if !landed {
		return nil
	}
	if err := s.Store.SetGoalStatus(ctx, g.ID, store.GoalLanded, ""); err != nil {
		return fmt.Errorf("every task of goal %s landed or was dropped but recording it failed: %w", g.ID, err)
	}
	s.res.GoalsLanded = append(s.res.GoalsLanded, g.ID)
	s.w.Logf("goal %s: landed", g.ID)
	return nil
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
	// The queue drain and re-publishes land a parent the forge reports merged.
	s.w.LandParent = s.landParent
	return s
}

// short abbreviates a commit SHA (claimwork.Short); the package's tests use it.
var short = claimwork.Short
