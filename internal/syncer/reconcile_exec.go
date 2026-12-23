package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// PassExecutor carries out the actions of a sync's reconcile pass (Options.Executor). Drain
// waits for the background work of the pass and hands back its results; Again reports, once
// Drain returned, whether the sync should run another pass (for tasks restacked onto a parent
// head that moved meanwhile).
type PassExecutor interface {
	reconcile.Executor
	Drain() error
	Again() bool
}

// Executor carries out the actions of reconcile.Run for a sync. It keeps one pipelined Stack
// per goal: each task is restacked in order while the gate and publish of the tasks restacked
// before it run in the background. Drain hands the steps' results and progress back in stack
// order.
type Executor struct {
	s      *syncer
	stacks map[string]*Stack[*Result]
	goals  []string // the goals with a stack, in the order they got one
	// missing are the tasks skipped because the forge reported their parent's review merged
	// while the fetched base lacked it (reconcile.Action.MergeMissing), until refetched: once
	// the sync fetched the base again for them, such a skip is recorded or blocks the task.
	missing   []string
	refetched bool
}

func newExecutor(s *syncer) *Executor {
	s.fanInBad = map[string]bool{}
	return &Executor{s: s, stacks: map[string]*Stack[*Result]{}}
}

func (e *Executor) emit(p *Step[*Result]) {
	e.s.res.add(p.Res)
	if e.s.Out != nil && p.Out.Len() > 0 {
		e.s.Out.Write(p.Out.Bytes())
	}
}

// Drain waits for every step of every goal and hands back their results.
func (e *Executor) Drain() error {
	var errs []error
	for _, g := range e.goals {
		errs = append(errs, e.stacks[g].Drain(true, e.emit))
	}
	return errors.Join(errs...)
}

// Again is false: one pass of the sync's executor is enough.
func (e *Executor) Again() bool { return false }

// step runs fn for task id as a step of its goal's stack, with a syncer that records into the
// step's result and writes to the step's buffer.
func (e *Executor) step(ctx context.Context, id string, fn func(ts *syncer, t store.Task, br store.Branch) error) error {
	goal, _ := store.SplitTaskID(id)
	st, ok := e.stacks[goal]
	if !ok {
		st = NewStack[*Result]()
		e.stacks[goal] = st
		e.goals = append(e.goals, goal)
	}
	if err := st.Drain(false, e.emit); err != nil {
		return err
	}
	t, err := e.s.Store.GetTask(ctx, id)
	if err != nil {
		return err
	}
	deps, err := e.s.Store.TaskDeps(ctx, id)
	if err != nil {
		return err
	}
	br, err := e.s.Store.GetBranch(ctx, id)
	if err != nil {
		return fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", id, t.Status, err)
	}
	p := st.Add(id, deps, &Result{})
	// The step writes its progress to its own buffer, handed back in stack order by emit; the
	// worker must get the same writer, so set it before building the syncer.
	so := e.s.Options
	so.Out = &p.Out
	ts := newSyncer(so, p.Res, p)
	ts.fanInBad = e.s.fanInBad
	ts.fetchedAt = e.s.fetchedAt
	err = ts.skipGone(fn(ts, t, br))
	p.Finish()
	return err
}

// Land records the task landed, with the merge detection of the sync. A running task cannot be
// claimed: it is landed only while none of its attempts runs and no live claim holds it
// (store.LandInterruptedRun); otherwise it is left to a later sync.
func (e *Executor) Land(ctx context.Context, a reconcile.Action) error {
	s := e.s
	method, commit, err := s.detectMerge(ctx, a.TaskID)
	if err != nil || method == "" {
		return err
	}
	br, err := s.Store.GetBranch(ctx, a.TaskID)
	if err != nil {
		return fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", a.TaskID, a.Expect.Status, err)
	}
	data := map[string]string{"published_sha": br.PublishedSHA}
	if a.Expect.Status == store.TaskVerified {
		data = map[string]string{"head_sha": br.HeadSHA}
	}
	if a.Expect.Status == store.TaskRunning {
		return s.landRunning(ctx, a.TaskID, method, commit, data)
	}
	return s.w.WithClaim(ctx, a.TaskID, a.Expect.Status, func() error {
		return s.land(ctx, a.TaskID, method, commit, data)
	})
}

// landRunning lands running task id, merged in commit by method, when none of its attempts
// runs and no live claim holds it. A task with a running attempt, or held, is left running and
// reported busy; a task no longer running is left to the next sync.
func (s *syncer) landRunning(ctx context.Context, id, method, commit string, data map[string]string) error {
	running, err := attemptRunning(ctx, s.Store, id)
	if err != nil {
		return fmt.Errorf("%s merged in %s, but whether an attempt of it runs cannot be told: %w; run `mill sync` again", id, strx.Short(commit), err)
	}
	if running != "" {
		s.w.Logf("%s: merged in %s, but %s; landed by a later sync once it ends", id, strx.Short(commit), running)
		s.res.Busy = append(s.res.Busy, Busy{TaskID: id, Doing: running})
		return nil
	}
	ok, err := s.Store.LandInterruptedRun(ctx, id, s.landReason())
	var be *store.BusyError
	if errors.As(err, &be) {
		s.w.Logf("%s: busy (%s); left unchanged", id, be.Doing)
		s.res.Busy = append(s.res.Busy, Busy{TaskID: id, Doing: be.Doing})
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s merged in %s but recording it as landed failed: %w", id, strx.Short(commit), err)
	}
	if !ok {
		return nil // recovered or run since it was read: left to the next sync
	}
	return s.landed(ctx, id, method, commit, data)
}

// attemptRunning describes the running attempt of task id, "" when none of its attempts runs.
func attemptRunning(ctx context.Context, st *store.Store, id string) (string, error) {
	as, err := st.Attempts(ctx, id)
	if err != nil {
		return "", err
	}
	for i := len(as) - 1; i >= 0; i-- {
		if as[i].Status == store.AttemptRunning {
			return fmt.Sprintf("attempt %d (%s) running", as[i].N, as[i].Role), nil
		}
	}
	return "", nil
}

// Restack rebases the task onto a.OntoSHA, re-gates and re-publishes it.
func (e *Executor) Restack(ctx context.Context, a reconcile.Action) error {
	return e.step(ctx, a.TaskID, func(ts *syncer, t store.Task, br store.Branch) error {
		if a.Onto == ts.Cfg.BaseBranch && !a.Landed && !claimwork.RestackBlocked(t) {
			// A branch that only conflicts with the moved base branch is the keeper's to
			// rebase (with conflict resolution): a sync moves a task onto the base branch only
			// off a landed parent or to retry a restack that blocked it. A published task is
			// reported with `mill keep`, which rebases it (`mill task rebase` refuses it).
			if store.IsPublished(t.Status) {
				ts.res.Conflicting = append(ts.res.Conflicting, BaseConflict{
					TaskID: t.ID, Base: a.Onto, Files: a.Conflicts, Command: "mill keep",
				})
			}
			return nil
		}
		return ts.w.WithClaim(ctx, t.ID, t.Status, func() error { return ts.rebase(ctx, t, br, a.Onto, a.OntoSHA, a.Landed) })
	})
}

// Gate settles a restack-blocked task that already holds its target: it gets back its status,
// is re-gated and re-published.
func (e *Executor) Gate(ctx context.Context, a reconcile.Action) error {
	return e.step(ctx, a.TaskID, func(ts *syncer, t store.Task, br store.Branch) error {
		return ts.w.WithClaim(ctx, t.ID, t.Status, func() error { return ts.settle(ctx, t, br, a.Onto, false) })
	})
}

// Republish pushes the published task again once its parents in the stack are done.
func (e *Executor) Republish(ctx context.Context, a reconcile.Action) error {
	return e.step(ctx, a.TaskID, func(ts *syncer, t store.Task, br store.Branch) error {
		if _, err := ts.step.WaitParents(ctx); err != nil {
			return err
		}
		stale, err := ts.publishedStale(ctx, t, br)
		if err != nil || !stale {
			return err
		}
		return ts.w.WithClaim(ctx, t.ID, t.Status, func() error {
			// Its review may have merged since the sync's fetch: it is landed, not re-gated and re-published.
			landed, err := ts.landedMeanwhile(ctx, t.ID)
			if err != nil || landed {
				return err
			}
			return ts.ops().Republish(ctx, t, ts.republishing())
		})
	})
}

// publishedStale reports whether the published commit of published task t (branch br) no
// longer matches its branch: it is not stacked on its published parent's published commit, or
// its tree is not the tree of the head. The published commit is rebuilt on the parent's, so it
// differs from the head even when there is nothing new to push.
func (s *syncer) publishedStale(ctx context.Context, t store.Task, br store.Branch) (bool, error) {
	if !store.IsPublished(t.Status) || br.PublishedSHA == "" {
		return false, nil
	}
	root := s.Paths.Root
	deps, err := s.Store.TaskDeps(ctx, t.ID)
	if err != nil {
		return false, err
	}
	if len(deps) == 1 {
		dep := deps[0]
		dt, err := s.Store.GetTask(ctx, dep)
		if err != nil {
			return false, err
		}
		if dt.Status == store.TaskVerified && dt.Approved {
			// An empty parent: the review below it is the one t is published on.
			on, err := publish.StackedOn(ctx, s.w.PublishOptions(t.ID), t.ID)
			if err != nil {
				return false, err
			}
			if on != "" {
				dep = on
				if dt, err = s.Store.GetTask(ctx, dep); err != nil {
					return false, err
				}
			}
		}
		db, err := s.Store.GetBranch(ctx, dep)
		if err != nil {
			return false, fmt.Errorf("dependency %s of %s has no branch: %w", dep, t.ID, err)
		}
		if store.IsPublished(dt.Status) && db.PublishedSHA != "" {
			parent, err := gitx.RevParse(ctx, root, br.PublishedSHA+"^")
			if err != nil {
				return false, fmt.Errorf("read the parent of %s's published commit %s: %w", t.ID, strx.Short(br.PublishedSHA), err)
			}
			if parent != db.PublishedSHA {
				return true, nil
			}
		}
	}
	pubTree, err := gitx.TreeOf(ctx, root, br.PublishedSHA)
	if err != nil {
		return false, err
	}
	headTree, err := gitx.TreeOf(ctx, root, br.HeadSHA)
	if err != nil {
		return false, err
	}
	return pubTree != headTree, nil
}

// Block blocks the task with the action's reason.
func (e *Executor) Block(ctx context.Context, a reconcile.Action) error {
	return e.step(ctx, a.TaskID, func(ts *syncer, t store.Task, _ store.Branch) error {
		return ts.w.WithClaim(ctx, t.ID, t.Status, func() error { return ts.w.Block(ctx, t.ID, a.Reason) })
	})
}

// WaitParent leaves the task for a later sync.
func (e *Executor) WaitParent(context.Context, reconcile.Action) error { return nil }

// Skip leaves the task alone, but for the cases Decide leaves to the sync: a running task on
// the branch of its landed parent is listed as busy, a published task whose parent review state
// could not be told is re-published (publish checks the parent again), and a fan-in task is
// restacked from all its dependencies (unless LeaveFanIn leaves it to the caller).
func (e *Executor) Skip(ctx context.Context, a reconcile.Action) error {
	s := e.s
	if a.MergeMissing != "" {
		return e.mergeMissing(ctx, a)
	}
	t, err := s.Store.GetTask(ctx, a.TaskID)
	if err != nil {
		return err
	}
	if t.Status == store.TaskRunning {
		return s.w.WithClaim(ctx, t.ID, t.Status, func() error { return nil })
	}
	if store.IsPublished(t.Status) && strings.HasPrefix(a.Reason, "not re-published:") {
		// Whether its parent's review is open could not be told: the re-publish asks again,
		// and waits for the parent when the dependency rule refuses it.
		return e.Republish(ctx, a)
	}
	deps, err := s.Store.TaskDeps(ctx, t.ID)
	if err != nil || len(deps) < 2 {
		return err
	}
	// A restack-blocked fan-in task is retried here even when the caller restacks fan-in tasks
	// itself: the caller only looks at verified and published tasks.
	if s.LeaveFanIn && !claimwork.RestackBlocked(t) {
		return nil
	}
	return e.step(ctx, a.TaskID, func(ts *syncer, t store.Task, br store.Branch) error {
		return ts.restackFanIn(ctx, t, br)
	})
}

// mergeMissing handles a task skipped because the forge reported the review of its parent
// a.MergeMissing merged while the fetched base lacks it. Before the sync fetched the base again
// it is only noted (the sync refetches and decides again). After, the task is blocked when its
// previous sync recorded the same (mergeMissingBefore); otherwise the skip is recorded as a
// sync-merge-missing event and listed as skipped.
func (e *Executor) mergeMissing(ctx context.Context, a reconcile.Action) error {
	s := e.s
	if !e.refetched {
		e.missing = append(e.missing, a.TaskID)
		return nil
	}
	p := a.MergeMissing
	pb, err := s.Store.GetBranch(ctx, p)
	if err != nil {
		return fmt.Errorf("load the branch of %s, the parent of %s: %w", p, a.TaskID, err)
	}
	again, err := s.mergeMissingBefore(ctx, a.TaskID, p)
	if err != nil {
		return err
	}
	if again {
		b := a
		b.Kind = reconcile.Block
		b.Reason = reconcile.ParentReviewMissingReason(a.TaskID, p, pb.PublishedRef, "merged into "+s.Cfg.BaseBranch, s.Cfg.Remote, s.Cfg.BaseBranch)
		return e.Block(ctx, b)
	}
	tip, err := gitx.RevParse(ctx, s.Paths.Root, "refs/remotes/"+s.upstream)
	if err != nil {
		return fmt.Errorf("read the tip of %s to record that %s is missing the review of %s: %w; fetch %s and run `mill sync` again", s.upstream, a.TaskID, p, err, s.Cfg.Remote)
	}
	goalID, _ := store.SplitTaskID(a.TaskID)
	if _, err := s.Store.AppendEvent(ctx, "sync-merge-missing", goalID, a.TaskID, store.SyncMergeMissingData{
		Parent: p, ParentRef: pb.PublishedRef, Base: s.Cfg.BaseBranch, BaseSHA: tip}); err != nil {
		return fmt.Errorf("record that %s is missing the review of %s: %w", a.TaskID, p, err)
	}
	s.res.Skipped = append(s.res.Skipped, Skipped{TaskID: a.TaskID, Reason: a.Reason})
	s.w.Logf("%s: skipped: %s", a.TaskID, a.Reason)
	return nil
}

// mergeMissingEvent records a sync that found the review of a task's parent merged on the
// forge but missing from the base, fetched again.
const mergeMissingEvent = "sync-merge-missing"

// mergeMissingBefore reports whether the previous sync of task id recorded the review of its
// parent p missing from the base: id's latest sync-merge-missing event names p, and since it
// neither p landed nor id was published, restacked or rebased.
func (s *syncer) mergeMissingBefore(ctx context.Context, id, p string) (bool, error) {
	evs, err := s.Store.TaskEvents(ctx, id)
	if err != nil {
		return false, fmt.Errorf("read the events of %s: %w", id, err)
	}
	var last store.Event
	for _, ev := range evs {
		if ev.Kind == mergeMissingEvent {
			last = ev
		}
	}
	if last.Seq == 0 {
		return false, nil
	}
	var d store.SyncMergeMissingData
	if err := json.Unmarshal(last.Data, &d); err != nil {
		return false, fmt.Errorf("read the %s event %d of %s: %w", mergeMissingEvent, last.Seq, id, err)
	}
	if d.Parent != p {
		return false, nil
	}
	for _, ev := range evs {
		if ev.Seq > last.Seq && (ev.Kind == "task-published" || ev.Kind == "task-restacked" || ev.Kind == "task-rebased") {
			return false, nil
		}
	}
	pevs, err := s.Store.TaskEvents(ctx, p)
	if err != nil {
		return false, fmt.Errorf("read the events of %s: %w", p, err)
	}
	for _, ev := range pevs {
		if ev.Seq > last.Seq && ev.Kind == "task-landed" {
			return false, nil
		}
	}
	return true, nil
}

// detectMerge is the merge detection of task id for reconcile: a published task by its
// published commit, a verified one by its branch head, and a task of any other status but
// landed and dropped (blocked, failed, pending, running) by the commit it was once published
// at. Both are "" when it has not merged, has no published commit or is landed or dropped.
func (s *syncer) detectMerge(ctx context.Context, id string) (method, commit string, err error) {
	t, err := s.Store.GetTask(ctx, id)
	if err != nil {
		return "", "", err
	}
	if t.Status == store.TaskLanded || t.Status == store.TaskDropped {
		return "", "", nil
	}
	br, err := s.Store.GetBranch(ctx, id)
	if errors.Is(err, store.ErrNotFound) && !store.IsPublished(t.Status) && t.Status != store.TaskVerified {
		return "", "", nil // never ran, so never published
	}
	if err != nil {
		return "", "", fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", id, t.Status, err)
	}
	switch {
	case store.IsPublished(t.Status):
		return s.publishedLanding(ctx, id, br)
	case t.Status == store.TaskVerified:
		return s.mergedLanding(ctx, id, br)
	}
	if br.PublishedSHA == "" {
		return "", "", nil
	}
	method, commit, err = s.landedBy(ctx, id, br.PublishedSHA)
	if err != nil {
		return "", "", fmt.Errorf("merge detection for %s: %w", id, err)
	}
	return method, commit, nil
}
