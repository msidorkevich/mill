package cli

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/store"
)

// baseNeedsRefresh reports whether the base CI state of the repository at root must be read
// again at a merge check: its stored state is red (tasks may be held for it), or the store's
// repository has an approved goal (about to start, so a stale red state would hold it).
func baseNeedsRefresh(ctx context.Context, s *store.Store, root string) (bool, error) {
	b, ok, err := s.BaseCI(ctx, root)
	if err != nil {
		return false, err
	}
	if ok && b.State == store.BaseCIRed {
		return true, nil
	}
	goals, err := s.ListGoals(ctx)
	if err != nil {
		return false, fmt.Errorf("list the goals to decide whether to refresh the base CI state: %w; check that the mill database is readable and retry", err)
	}
	for _, g := range goals {
		if g.Status == store.GoalApproved {
			return true, nil
		}
	}
	return false, nil
}
