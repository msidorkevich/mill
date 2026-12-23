package syncer

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/store"
)

// LandGoalIfFinished marks a goal landed when every one of its tasks has landed or been
// dropped, and at least one has landed. A draft goal or one already landed or dropped is left alone.
// landed reports whether this call marked it.
func LandGoalIfFinished(ctx context.Context, st *store.Store, goalID string) (landed bool, err error) {
	g, err := st.GetGoal(ctx, goalID)
	if err != nil {
		return false, err
	}
	if store.GoalClosed(g.Status) || g.Status == store.GoalDraft {
		return false, nil
	}
	tasks, err := st.GoalTasks(ctx, g.ID)
	if err != nil {
		return false, err
	}
	if len(tasks) == 0 {
		return false, nil
	}
	anyLanded := false
	for _, t := range tasks {
		if !store.Finished(t.Status) {
			return false, nil
		}
		anyLanded = anyLanded || t.Status == store.TaskLanded
	}
	if !anyLanded {
		return false, nil
	}
	if err := st.SetGoalStatus(ctx, g.ID, store.GoalLanded, ""); err != nil {
		return false, fmt.Errorf("every task of goal %s landed or was dropped but recording it failed: %w", g.ID, err)
	}
	return true, nil
}
