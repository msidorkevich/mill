package needs

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/waits"
)

// RestackParent is the parent of task id that its restack waits for: its first dependency,
// the task it is restacked onto. It is "" when the task has no dependency.
func RestackParent(ctx context.Context, s *store.Store, id string) (string, error) {
	deps, err := s.TaskDeps(ctx, id)
	if err != nil {
		return "", fmt.Errorf("read the dependencies of %s for its parent: %w", id, err)
	}
	if len(deps) == 0 {
		return "", nil
	}
	return deps[0], nil
}

// restackWaitItem is the informational item of task t waiting to restack: its parent has not
// moved onto its new base yet. It has no command. ok is false when t does not wait. What is
// built from the wait waits.Of derives: when that is a restack, the item names its parent, or is
// its dead text when nothing will end it. Of can put another wait of t first (of the approval
// queue, or recorded on t); then the dependencies say which parent has not landed.
func restackWaitItem(ctx context.Context, s *store.Store, goalID string, t store.Task) (Item, bool, error) {
	if t.RestackWait == "" {
		return Item{}, false, nil
	}
	// The zero options suffice: a restack wait is dead only when its parent is gone, which needs
	// no clock or tree comparison.
	w, ok, err := waits.Of(ctx, s, t.ID, waits.Options{})
	if err != nil {
		return Item{}, false, fmt.Errorf("derive the wait of %s to restack: %w", t.ID, err)
	}
	if !ok {
		return Item{}, false, nil
	}
	what, err := restackWhat(ctx, s, t, w)
	if err != nil {
		return Item{}, false, err
	}
	return Item{Kind: KindRestackWait, GoalID: goalID, TaskID: t.ID, Title: t.Title, What: what, Info: true}, true, nil
}

// restackWhat is the text of the restack-wait item of task t, whose derived wait is w.
func restackWhat(ctx context.Context, s *store.Store, t store.Task, w waits.TaskWait) (string, error) {
	const notMoved = "waiting to restack: parent %s has not moved onto its new base yet"
	if w.Wait.Kind == store.WaitParent && w.Wait.For == store.WaitForRestack {
		if w.Dead {
			return w.Text(), nil
		}
		// With Base or Ref set it is a wait of the approval queue, whose tasks need not be
		// the parent t is restacked onto.
		if w.Wait.Base == "" && w.Wait.Ref == "" && len(w.Wait.Tasks) > 0 {
			return fmt.Sprintf(notMoved, w.Wait.Tasks[0]), nil
		}
	}
	parent, err := RestackParent(ctx, s, t.ID)
	if err != nil {
		return "", err
	}
	if parent == "" {
		return "waiting to restack: " + t.RestackWait, nil
	}
	deps, err := s.TaskDeps(ctx, t.ID)
	if err != nil {
		return "", fmt.Errorf("read the dependencies of %s for whether they landed: %w", t.ID, err)
	}
	for _, id := range deps {
		dep, err := s.GetTask(ctx, id)
		if err != nil {
			return "", fmt.Errorf("read %s, a dependency of %s, for whether it landed: %w", id, t.ID, err)
		}
		if dep.Status != store.TaskLanded {
			return fmt.Sprintf(notMoved, id), nil
		}
	}
	return fmt.Sprintf("waiting to restack: parent %s has landed; the next pass restacks it", parent), nil
}
