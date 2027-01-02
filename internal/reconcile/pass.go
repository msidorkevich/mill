package reconcile

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/store"
)

// Executor carries out the actions of a pass, one method per Kind. An error stops the pass.
type Executor interface {
	Land(ctx context.Context, a Action) error
	Restack(ctx context.Context, a Action) error
	Gate(ctx context.Context, a Action) error
	Republish(ctx context.Context, a Action) error
	Block(ctx context.Context, a Action) error
	WaitParent(ctx context.Context, a Action) error
	Skip(ctx context.Context, a Action) error
}

// RetryPublisher is implemented by an Executor that carries out RetryPublish actions; it
// re-checks the action itself. A pass whose executor does not implement it leaves those tasks
// alone.
type RetryPublisher interface {
	RetryPublish(ctx context.Context, a Action) error
}

// Skipped is a task whose action a pass did not take because the task (or a dependency of it)
// changed since the snapshot. The next pass decides it again.
type Skipped struct {
	TaskID string
	Reason string
}

// Report is what one pass did: the actions it executed, in order, and the tasks it skipped.
type Report struct {
	Executed []Action
	Skipped  []Skipped
}

// Run is one reconcile pass: it reads the snapshot once, decides on it and, for each action in
// order, re-checks the task (Recheck, which calls d.BeforeAct first; Skip and WaitParent
// actions, which change nothing, and RetryPublish actions, which the executor re-checks itself,
// only get d.BeforeAct) and calls the executor
// method of its kind. A stale action is recorded in Report.Skipped, and so are the actions
// decided for the task's descendants; the pass goes on with the next action. A WaitParent
// action whose dependency's head or status an earlier action of the pass changed is decided again on a
// fresh read of that task alone, so that a whole stack is restacked in one pass. A re-check
// error or an executor error stops the pass and is returned with what was done so far.
func Run(ctx context.Context, d Deps, ex Executor) (Report, error) {
	s, err := Read(ctx, d)
	if err != nil {
		return Report{}, err
	}
	loose, err := addLooseTasks(ctx, d, &s)
	if err != nil {
		return Report{}, err
	}
	p := &pass{d: d, ex: ex, s: s, skipped: map[string]bool{}, acted: map[string]bool{}}
	for _, a := range Decide(s) {
		if loose[a.TaskID] && a.Kind != Land {
			continue
		}
		if err := p.run(ctx, a); err != nil {
			return p.rep, err
		}
	}
	return p.rep, nil
}

// addLooseTasks adds to s, when d selects every goal, the tasks that belong to no goal and that
// the merge detection runs on (published and verified ones, and blocked, failed, pending or
// running ones with a published commit), as one more goal walked last. A pass only lands them:
// they are not part of a stack to restack. It returns them.
func addLooseTasks(ctx context.Context, d Deps, s *Snapshot) (map[string]bool, error) {
	loose := map[string]bool{}
	if d.Goal != "" || len(d.Tasks) > 0 {
		return loose, nil
	}
	var g Goal
	for _, status := range []string{store.TaskPublished, store.TaskCIGreen, store.TaskCIRed,
		store.TaskMergeable, store.TaskVerified, store.TaskBlocked, store.TaskFailed, store.TaskPending, store.TaskRunning} {
		ts, err := d.Store.TaskSummaries(ctx, status)
		if err != nil {
			return nil, fmt.Errorf("list the %s tasks: %w", status, err)
		}
		for _, ts := range ts {
			if goal, _ := store.SplitTaskID(ts.ID); goal != "" {
				continue
			}
			if _, ok := s.Tasks[ts.ID]; ok {
				continue
			}
			if err := loadTask(ctx, d.Store, s.Tasks, ts.ID); err != nil {
				return nil, err
			}
			t := s.Tasks[ts.ID]
			if !mergeChecked(t.Status, t.Branch.PublishedSHA) {
				delete(s.Tasks, ts.ID)
				continue
			}
			if err := d.readRepo(ctx, *s, &t); err != nil {
				return nil, err
			}
			s.Tasks[ts.ID] = t
			loose[ts.ID] = true
			g.Order = append(g.Order, ts.ID)
		}
	}
	if len(g.Order) > 0 {
		s.Goals = append(s.Goals, g)
	}
	return loose, nil
}

type pass struct {
	d       Deps
	ex      Executor
	s       Snapshot
	rep     Report
	skipped map[string]bool // tasks skipped in this pass
	acted   map[string]bool // tasks whose head or status an action of this pass changed
}

func (p *pass) run(ctx context.Context, a Action) error {
	if from := p.skippedAncestor(a.TaskID, map[string]bool{}); from != "" {
		p.skip(a.TaskID, fmt.Sprintf("its dependency %s was skipped in this pass", from))
		return nil
	}
	if a.Kind == WaitParent && p.parentActed(a.TaskID) {
		na, ok, err := p.redecide(ctx, a.TaskID)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		a = na
	}
	if a.Kind != Skip && a.Kind != WaitParent && a.Kind != RetryPublish {
		// Skip and WaitParent leave the task as it is: there is nothing to re-check, and a
		// parent forge state the snapshot could not tell would fail the re-check.
		v, err := Recheck(ctx, p.d, a)
		if err != nil {
			return err
		}
		if !v.Proceed {
			p.skip(a.TaskID, v.Reason)
			return nil
		}
	} else if p.d.BeforeAct != nil {
		p.d.BeforeAct(a)
	}
	if err := p.exec(ctx, a); err != nil {
		return err
	}
	p.rep.Executed = append(p.rep.Executed, a)
	switch a.Kind {
	case Restack, Gate, Skip:
		changed, err := p.changed(ctx, a)
		if err != nil {
			return err
		}
		p.acted[a.TaskID] = changed
	}
	return nil
}

// changed reports whether a's task has another status (store.SameStatus) or head than a was
// decided on.
func (p *pass) changed(ctx context.Context, a Action) (bool, error) {
	t, err := p.d.Store.GetTask(ctx, a.TaskID)
	if err != nil {
		return false, fmt.Errorf("reload %s after its %s: %w", a.TaskID, a.Kind, err)
	}
	br, err := p.d.branch(ctx, a.TaskID)
	if err != nil {
		return false, fmt.Errorf("reload the branch of %s after its %s: %w", a.TaskID, a.Kind, err)
	}
	return !store.SameStatus(t.Status, a.Expect.Status) || br.HeadSHA != a.Expect.HeadSHA, nil
}

func (p *pass) exec(ctx context.Context, a Action) error {
	switch a.Kind {
	case Land:
		return p.ex.Land(ctx, a)
	case Restack:
		return p.ex.Restack(ctx, a)
	case Gate:
		return p.ex.Gate(ctx, a)
	case Republish:
		return p.ex.Republish(ctx, a)
	case Block:
		return p.ex.Block(ctx, a)
	case WaitParent:
		return p.ex.WaitParent(ctx, a)
	case Skip:
		return p.ex.Skip(ctx, a)
	case RetryPublish:
		if rp, ok := p.ex.(RetryPublisher); ok {
			return rp.RetryPublish(ctx, a)
		}
		return nil
	}
	return fmt.Errorf("reconcile: action %s on %s has an unknown kind", a.Kind, a.TaskID)
}

func (p *pass) skip(id, reason string) {
	p.skipped[id] = true
	p.rep.Skipped = append(p.rep.Skipped, Skipped{TaskID: id, Reason: reason})
}

// skippedAncestor is the first dependency of id, direct or not, skipped in this pass; "" when
// none was.
func (p *pass) skippedAncestor(id string, seen map[string]bool) string {
	for _, dep := range p.s.Tasks[id].Deps {
		if seen[dep] {
			continue
		}
		seen[dep] = true
		if p.skipped[dep] {
			return dep
		}
		if from := p.skippedAncestor(dep, seen); from != "" {
			return from
		}
	}
	return ""
}

func (p *pass) parentActed(id string) bool {
	for _, dep := range p.s.Tasks[id].Deps {
		if p.acted[dep] {
			return true
		}
	}
	return false
}

// redecide reads task id alone again and decides it; ok is false when it needs no action now.
func (p *pass) redecide(ctx context.Context, id string) (Action, bool, error) {
	d := p.d
	d.Goal, _ = store.SplitTaskID(id)
	d.Tasks = []string{id}
	d.Fetched = nil // this read does not follow a fetch
	s, err := Read(ctx, d)
	if err != nil {
		return Action{}, false, fmt.Errorf("decide %s again after its dependency changed in this pass: %w", id, err)
	}
	for _, a := range Decide(s) {
		if a.TaskID == id {
			return a, true, nil
		}
	}
	return Action{}, false, nil
}
