package nowrun

import (
	"context"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/waits"
)

// waitRows lists one row for each task that waits, as waits.All derives it, without the live
// waits that mill needs lists as merge items.
func waitRows(ctx context.Context, s *store.Store, o waits.Options) ([]Row, error) {
	ws, err := waits.All(ctx, s, o)
	if err != nil {
		return nil, err
	}
	var out []Row
	for _, w := range ws {
		if !w.Dead && mergeItemWait(w) {
			continue
		}
		out = append(out, Row{Kind: KindWait, TaskID: w.TaskID, State: w.Status, Waits: w.Text(), Dead: w.Dead, Wait: w.Wait})
	}
	return out, nil
}

// mergeItemWait reports whether w is what a merge item of mill needs waits for: the CI run or
// the merge of its PR, or its parents to land while it is published.
func mergeItemWait(w waits.TaskWait) bool {
	switch w.Wait.Kind {
	case store.WaitCIRun, store.WaitPRMerge:
		return true
	case store.WaitParent:
		return w.Wait.For == store.WaitForLand && store.IsPublished(w.Status)
	}
	return false
}
