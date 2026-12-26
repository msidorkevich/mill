package needs

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/store"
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
// moved onto its new base yet. It has no command. ok is false when t does not wait.
func restackWaitItem(ctx context.Context, s *store.Store, goalID string, t store.Task) (Item, bool, error) {
	if t.RestackWait == "" {
		return Item{}, false, nil
	}
	parent, err := RestackParent(ctx, s, t.ID)
	if err != nil {
		return Item{}, false, err
	}
	what := "waiting to restack: " + t.RestackWait
	if parent != "" {
		what = fmt.Sprintf("waiting to restack: parent %s has not moved onto its new base yet", parent)
	}
	return Item{Kind: KindRestackWait, GoalID: goalID, TaskID: t.ID, Title: t.Title, What: what, Info: true}, true, nil
}
