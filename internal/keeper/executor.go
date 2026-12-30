package keeper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/syncer"
)

// executor carries out the actions of the keeper's reconcile pass (syncer.Options.Executor).
// It restacks with the resolver the tasks that only conflict with the moved base branch, the
// tasks stacked on a parent it restacked in the same pass and fan-in tasks: each in a pipelined
// step of its goal, whose gate goes to the fixer when red (or to CI, restack_gate = "ci"). It
// leaves the landings, the re-gates of restack-blocked tasks, the re-publishes, the blocks and
// the other restacks to the sync's executor. A task restacked onto a parent head that the
// fixer moved meanwhile is stale: Again asks for another pass, which restacks it onto the
// fixed head.
type executor struct {
	k       *keeper // the pass's keeper, reporting into its Result
	sx      *syncer.Executor
	d       reconcile.Deps
	rt      *stepRouter // routes the pipeline's lines of a stepped task to its step; nil without pipeline output
	stacks  map[string]*syncer.Stack[*Result]
	goals   []string        // the goals with a stack, in the order they got one
	inStack map[string]bool // the tasks with a step in this pass
	stale   map[string]bool // the tasks a previous pass left stale: this pass restacks them
	stepped map[string]bool // every task stepped in this keeper pass
	rounds  int
}

func newExecutor(k *keeper, sx *syncer.Executor, d reconcile.Deps) *executor {
	e := &executor{k: k, sx: sx, d: d, stale: map[string]bool{}, stepped: map[string]bool{}}
	e.reset()
	if k.Pipeline.Out != nil {
		e.rt = &stepRouter{out: k.Pipeline.Out, steps: map[string]io.Writer{}}
		k.Pipeline.Progress = e.rt.progress
	}
	return e
}

// close gives the pipeline its own output back.
func (e *executor) close() {
	if e.rt != nil {
		e.k.Pipeline.Progress = nil
	}
}

// reset starts a new pass with empty stacks.
func (e *executor) reset() {
	e.stacks, e.goals, e.inStack = map[string]*syncer.Stack[*Result]{}, nil, map[string]bool{}
	if e.rt != nil {
		e.rt.reset()
	}
}

// inScope reports whether task id belongs to the goal the keeper keeps (every goal when none).
func (e *executor) inScope(id string) bool {
	goal, _ := store.SplitTaskID(id)
	return e.k.Goal == "" || goal == e.k.Goal
}

func (e *executor) emit(p *syncer.Step[*Result]) {
	e.k.res.add(p.Res)
	if e.k.Out != nil && p.Out.Len() > 0 {
		e.k.Out.Write(p.Out.Bytes())
	}
}

// step runs fn for task id as a step of its goal's stack, with a keeper that records into the
// step's result and writes to the step's buffer. A task without a branch is left alone and
// listed as skipped.
func (e *executor) step(ctx context.Context, id string, fn func(tk *keeper, t store.Task, br store.Branch) error) error {
	k := e.k
	goal, _ := store.SplitTaskID(id)
	st, ok := e.stacks[goal]
	if !ok {
		st = syncer.NewStack[*Result]()
		e.stacks[goal] = st
		e.goals = append(e.goals, goal)
	}
	if err := st.Drain(false, e.emit); err != nil {
		return err
	}
	t, err := k.Store.GetTask(ctx, id)
	if err != nil {
		return err
	}
	deps, err := k.Store.TaskDeps(ctx, id)
	if err != nil {
		return err
	}
	br, err := k.Store.GetBranch(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		k.skip(id, "no branch recorded for the task")
		return nil
	}
	if err != nil {
		return fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", id, t.Status, err)
	}
	if br.Name == "" {
		k.skip(id, "the task's recorded branch has no name")
		return nil
	}
	p := st.Add(id, deps, &Result{})
	e.inStack[id], e.stepped[id] = true, true
	tk := &keeper{Options: k.Options, upstream: k.upstream, res: p.Res, step: p, recheck: k.recheck, fanInBad: k.fanInBad}
	tk.Out = &p.Out
	if e.rt != nil {
		e.rt.add(id, &p.Out)
	}
	err = tk.skipGone(id, fn(tk, t, br))
	p.Finish()
	return err
}

// mine reports whether the keeper restacks a's task itself: one that only conflicts with the
// moved base branch, a published or approved verified one off a landed parent with
// restack_gate = "ci", one stacked on a parent restacked by the keeper in this pass, and one a
// previous pass left stale. The sync restacks the others (off a landed parent otherwise, onto
// a moved parent, a restack-blocked retry) as it does on its own.
func (e *executor) mine(ctx context.Context, a reconcile.Action) (bool, error) {
	if !e.inScope(a.TaskID) {
		return false, nil
	}
	if e.stale[a.TaskID] {
		return true, nil
	}
	if a.Landed && e.k.Cfg.RestackGateCI() && store.IsPublished(a.Expect.Status) {
		// A published task whose parent landed moves onto the base branch in the pass that
		// lands the parent and is re-published at once, CI being its check (deferGateToCI).
		// With restack_gate = "local" the sync moves it, queueing its gate with QueueWork.
		return true, nil
	}
	if a.Landed && e.k.Cfg.RestackGateCI() && a.Expect.Status == store.TaskVerified {
		// So does an approved verified task: it is pushed once moved (ciPush).
		t, err := e.k.Store.GetTask(ctx, a.TaskID)
		if err != nil {
			return false, fmt.Errorf("load %s to check its approval before moving it off its landed parent: %w", a.TaskID, err)
		}
		current, err := e.k.approvalCurrent(ctx, t)
		if err != nil || current {
			return current, err
		}
	}
	if a.Onto == e.k.Cfg.BaseBranch && !a.Landed && a.Expect.Status != store.TaskBlocked {
		return true, nil
	}
	for _, p := range a.Expect.Parents {
		if e.inStack[p.ID] {
			return true, nil
		}
	}
	return false, nil
}

// Restack rebases the task onto a.OntoSHA with rerere and the resolver (rebase), re-gates and
// re-publishes it; a red gate goes to the fixer.
func (e *executor) Restack(ctx context.Context, a reconcile.Action) error {
	if mine, err := e.mine(ctx, a); err != nil || !mine {
		if err != nil {
			return err
		}
		return e.sx.Restack(ctx, a)
	}
	onto := a.Onto
	if onto == e.k.Cfg.BaseBranch && !a.Landed {
		onto = e.k.upstream
	}
	return e.step(ctx, a.TaskID, func(tk *keeper, t store.Task, br store.Branch) error {
		return tk.withClaim(ctx, t.ID, t.Status, func() error {
			tk.claims().Logf("%s: %s; rebasing onto %s (%s)", t.ID, a.Reason, onto, strx.Short(a.OntoSHA))
			return tk.rebase(ctx, t, br, onto, a.OntoSHA, a.Landed)
		})
	})
}

// Land records the task landed (the sync's executor).
func (e *executor) Land(ctx context.Context, a reconcile.Action) error { return e.sx.Land(ctx, a) }

// Gate re-gates a restack-blocked task that holds its target (the sync's executor, which lists
// a red gate in Result.Sync.GateRed for the fixer).
func (e *executor) Gate(ctx context.Context, a reconcile.Action) error { return e.sx.Gate(ctx, a) }

// Republish pushes the published task again (the sync's executor).
func (e *executor) Republish(ctx context.Context, a reconcile.Action) error {
	return e.sx.Republish(ctx, a)
}

// Block blocks the task (the sync's executor).
func (e *executor) Block(ctx context.Context, a reconcile.Action) error { return e.sx.Block(ctx, a) }

// WaitParent leaves the task for a later pass and lists it as skipped.
func (e *executor) WaitParent(_ context.Context, a reconcile.Action) error {
	if e.inScope(a.TaskID) {
		e.k.skip(a.TaskID, a.Reason)
	}
	return nil
}

// Skip restacks a fan-in task from all its dependencies with the resolver (restackFanIn), once
// a re-check finds it unchanged and unmerged; it leaves running tasks and re-publishes whose
// parent's review state could not be told to the sync's executor, and lists the other tasks as
// skipped.
func (e *executor) Skip(ctx context.Context, a reconcile.Action) error {
	k := e.k
	t, err := k.Store.GetTask(ctx, a.TaskID)
	if err != nil {
		return err
	}
	if t.Status == store.TaskRunning || strings.HasPrefix(a.Reason, "not re-published:") || !e.inScope(a.TaskID) {
		return e.sx.Skip(ctx, a)
	}
	deps, err := k.Store.TaskDeps(ctx, t.ID)
	if err != nil {
		return err
	}
	if len(deps) < 2 {
		k.skip(a.TaskID, a.Reason)
		return nil
	}
	// The fan-in's own state and merge are re-checked; its parents may have moved in this pass,
	// which is what its restack is for.
	ra, d := a, e.d
	ra.Expect.Parents, d.BeforeAct = nil, nil
	v, err := reconcile.Recheck(ctx, d, ra)
	if err != nil {
		return err
	}
	if !v.Proceed {
		k.skip(a.TaskID, v.Reason)
		return nil
	}
	return e.step(ctx, a.TaskID, func(tk *keeper, t store.Task, br store.Branch) error {
		return tk.restackFanIn(ctx, t, br)
	})
}

// retryPublishReason is the reason of the retry-held keeper work RetryPublish queues.
const retryPublishReason = "retry: publish refused after the base moved"

// RetryPublish queues the retry of a task whose publish was refused after the base moved, once
// a re-check finds it as decided and still blocked that way: the retry-held keeper work moves,
// gates and publishes it. A retry already queued or running is not queued again.
func (e *executor) RetryPublish(ctx context.Context, a reconcile.Action) error {
	k := e.k
	if !e.inScope(a.TaskID) {
		return nil
	}
	d := e.d
	d.BeforeAct = nil // the pass called it already
	v, err := reconcile.Recheck(ctx, d, a)
	if err != nil {
		return err
	}
	if !v.Proceed {
		k.skip(a.TaskID, v.Reason)
		return nil
	}
	t, err := k.Store.GetTask(ctx, a.TaskID)
	if err != nil {
		return fmt.Errorf("load %s to check its publish block before queueing its retry: %w", a.TaskID, err)
	}
	if t.Status != store.TaskBlocked || t.PublishBlocked == 0 || t.PublishBlockCause != store.PublishBlockBaseMoved {
		k.skip(a.TaskID, "no longer blocked by a publish refused after the base moved")
		return nil
	}
	wid, queued, err := k.Store.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandRetryHeld, TaskID: a.TaskID, Reason: retryPublishReason}, k.now())
	if err != nil {
		return fmt.Errorf("%s: queue the retry of its publish: %w", a.TaskID, err)
	}
	k.res.Queued = append(k.res.Queued, QueuedWork{ID: wid, Kind: store.CommandRetryHeld, TaskID: a.TaskID, Reason: retryPublishReason, Queued: queued})
	if queued {
		k.claims().Logf("%s: %s; queued its retry", a.TaskID, a.Reason)
	} else {
		k.claims().Logf("%s: retry already queued (keeper work %d)", a.TaskID, wid)
	}
	return nil
}

// Drain waits for the keeper's steps and the sync's and hands back their results.
func (e *executor) Drain() error {
	var errs []error
	for _, g := range e.goals {
		errs = append(errs, e.stacks[g].Drain(true, e.emit))
	}
	return errors.Join(append(errs, e.sx.Drain())...)
}

// Again reports whether a task of this pass went stale (its parent moved after its restack): it
// is restacked in another pass. Each pass needs a fix, so the passes are bounded by the tasks
// stepped; past that bound, the stale tasks are left for the next keeper pass.
func (e *executor) Again() bool {
	stale := map[string]bool{}
	var ids []string
	for _, g := range e.goals {
		for _, id := range e.stacks[g].Stale() {
			stale[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return false
	}
	e.rounds++
	if e.rounds > len(e.stepped) {
		for _, id := range ids {
			e.k.skip(id, "its parent's head kept moving during this pass; the next pass restacks it")
		}
		return false
	}
	e.stale = stale
	e.reset()
	return true
}
