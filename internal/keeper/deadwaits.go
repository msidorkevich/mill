package keeper

import (
	"context"
	"fmt"
	"slices"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/waits"
)

// recordDeadWaits records a dead-wait event for each task in the pass's scope that waits for
// something nothing will end any more, and logs it the first time. It takes no action on the
// task.
func (k *keeper) recordDeadWaits(ctx context.Context) error {
	tasks, err := k.Store.TaskSummaries(ctx, "")
	if err != nil {
		return fmt.Errorf("list the tasks to look for dead waits: %w; fix the cause and run the pass again", err)
	}
	opts := waits.Options{Now: k.now, CIStartGrace: k.Cfg.CIStartGrace.Duration, SameTree: k.sameTree}
	for _, t := range tasks {
		if g, _ := store.SplitTaskID(t.ID); store.Finished(t.Status) || k.Goal != "" && g != k.Goal {
			continue
		}
		if len(k.Tasks) > 0 && !slices.Contains(k.Tasks, t.ID) {
			continue
		}
		if slices.Contains(k.pollFailed, t.ID) {
			continue // its CI could not be read: reported already, and the pass goes on
		}
		// One task at a time, what waits.All returns for it: All would fail on a task skipped here.
		w, ok, err := waits.Of(ctx, k.Store, t.ID, opts)
		if err != nil {
			return fmt.Errorf("look for a dead wait of %s: %w; fix the cause and run the pass again", t.ID, err)
		}
		if !ok || !w.Dead {
			continue
		}
		recorded, err := k.Store.RecordDeadWait(ctx, t.ID, w.Wait, w.Text(), w.Why)
		if err != nil {
			return fmt.Errorf("record the dead wait of %s: %w; fix the cause and run the pass again", t.ID, err)
		}
		if recorded {
			k.claims().Logf("%s: %s", t.ID, w.Text())
		}
	}
	return nil
}

// sameTree reports whether commits a and b of the repository have the same tree.
func (k *keeper) sameTree(ctx context.Context, a, b string) (bool, error) {
	ta, err := gitx.TreeOf(ctx, k.Paths.Root, a)
	if err != nil {
		return false, err
	}
	tb, err := gitx.TreeOf(ctx, k.Paths.Root, b)
	if err != nil {
		return false, err
	}
	return ta == tb, nil
}
