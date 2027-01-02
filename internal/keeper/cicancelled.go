package keeper

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// cancelledAgainLogged is the last head a second cancellation was logged for, by repository
// and task, so that the line is logged once per head, not on every pass.
var cancelledAgainLogged = struct {
	sync.Mutex
	m map[[2]string]string
}{m: map[[2]string]string{}}

// ciRerunCancelled re-runs the CI of every published task whose latest CI record, at the
// published head, is pending only because of cancelled workflow runs (hook.CancelledRun). It
// re-runs at most once per published head. It never counts as a CI failure: no fixer starts
// and the task is not sent back. It does nothing without a status hook.
func (k *keeper) ciRerunCancelled(ctx context.Context) error {
	if k.Cfg.Status == "" {
		return nil
	}
	tasks, err := k.Store.PublishedSummaries(ctx)
	if err != nil {
		return fmt.Errorf("list the published tasks to re-run their cancelled CI runs: %w", err)
	}
	for _, ts := range tasks {
		if g, _ := store.SplitTaskID(ts.ID); k.Goal != "" && g != k.Goal {
			continue
		}
		if len(k.Tasks) > 0 && !slices.Contains(k.Tasks, ts.ID) {
			continue
		}
		if slices.Contains(k.pollFailed, ts.ID) {
			continue
		}
		if err := k.claims().WithClaim(ctx, ts.ID, ts.Status, func() error {
			return k.ciCancelledTask(ctx, ts.ID)
		}); err != nil {
			return err
		}
	}
	return nil
}

// ciCancelledTask re-runs the cancelled CI run of the claimed published task id when due.
func (k *keeper) ciCancelledTask(ctx context.Context, id string) error {
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return fmt.Errorf("task %s is published but its branch cannot be loaded: %w", id, err)
	}
	rec, found, err := cistatus.Latest(ctx, k.Store, id)
	if err != nil || !found || rec.State != "pending" || br.PublishedSHA == "" || rec.SHA != br.PublishedSHA {
		return err
	}
	var names []string
	for _, c := range rec.Checks {
		switch {
		case c.Cancelled == hook.CancelledRun:
			names = append(names, c.Name)
		case c.State == "pending":
			return nil // CI still works on the head
		}
	}
	if len(names) == 0 {
		return nil
	}
	evs, err := k.Store.TaskEvents(ctx, id)
	if err != nil {
		return fmt.Errorf("read the events of %s to see whether its cancelled CI run was re-run: %w", id, err)
	}
	for _, e := range evs {
		if e.Kind != CIRerunEvent {
			continue
		}
		var d rerunEvent
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", e.Kind, e.Seq, id, err)
		}
		if d.SHA != rec.SHA || d.Reason != store.CIRerunReasonCancelled {
			continue
		}
		if rec.Seq <= d.Seq {
			return nil
		}
		key := [2]string{k.Paths.Root, id}
		cancelledAgainLogged.Lock()
		same := cancelledAgainLogged.m[key] == rec.SHA
		cancelledAgainLogged.m[key] = rec.SHA
		cancelledAgainLogged.Unlock()
		if !same {
			k.claims().Logf("%s: CI run %v was cancelled again at %s; not re-running it again", id, names, strx.Short(rec.SHA))
		}
		return nil
	}
	_, err = k.ciRerun(ctx, id, rec, names, store.CIRerunReasonCancelled)
	return err
}
