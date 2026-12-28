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

// ciNoRunnerMax is how many times the CI jobs cancelled before they got a runner are re-run
// per published head.
const ciNoRunnerMax = 3

// noRunnerLimitLogged is the last head the no-runner limit was logged for, by repository and
// task, so that the line is logged once per head, not on every pass.
var noRunnerLimitLogged = struct {
	sync.Mutex
	m map[[2]string]string
}{m: map[[2]string]string{}}

// ciRerunNoRunner re-runs the CI of every published task whose latest CI record, at the
// published head, has a check cancelled before it got a runner (hook.CancelledNoRunner). It
// re-runs at most ciNoRunnerMax times per head and once per CI record. It never counts as a CI
// failure: no fixer starts and the task is not sent back. It does nothing without a status hook.
func (k *keeper) ciRerunNoRunner(ctx context.Context) error {
	if k.Cfg.Status == "" {
		return nil
	}
	tasks, err := k.Store.PublishedSummaries(ctx)
	if err != nil {
		return fmt.Errorf("list the published tasks to re-run their CI jobs that got no runner: %w", err)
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
			return k.ciNoRunnerTask(ctx, ts.ID)
		}); err != nil {
			return err
		}
	}
	return nil
}

// ciNoRunnerTask re-runs the no-runner checks of the claimed published task id when due.
func (k *keeper) ciNoRunnerTask(ctx context.Context, id string) error {
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return fmt.Errorf("task %s is published but its branch cannot be loaded: %w", id, err)
	}
	rec, found, err := cistatus.Latest(ctx, k.Store, id)
	if err != nil || !found || br.PublishedSHA == "" || rec.SHA != br.PublishedSHA {
		return err
	}
	var names []string
	for _, c := range rec.Checks {
		if c.Cancelled == hook.CancelledNoRunner {
			names = append(names, c.Name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	evs, err := k.Store.TaskEvents(ctx, id)
	if err != nil {
		return fmt.Errorf("read the events of %s to see whether its CI jobs without a runner were re-run: %w", id, err)
	}
	count, last := 0, int64(0)
	for _, e := range evs {
		if e.Kind != CIRerunEvent {
			continue
		}
		var d rerunEvent
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", e.Kind, e.Seq, id, err)
		}
		if d.SHA != rec.SHA || d.Reason != store.CIRerunReasonNoRunner {
			continue
		}
		count++
		last = max(last, d.Seq)
	}
	if rec.Seq <= last {
		return nil
	}
	if count >= ciNoRunnerMax {
		key := [2]string{k.Paths.Root, id}
		noRunnerLimitLogged.Lock()
		same := noRunnerLimitLogged.m[key] == rec.SHA
		noRunnerLimitLogged.m[key] = rec.SHA
		noRunnerLimitLogged.Unlock()
		if same {
			return nil
		}
		k.claims().Logf("%s: CI jobs %v got no runner at %s again after %d re-runs; not re-running them again", id, names, strx.Short(rec.SHA), count)
		return nil
	}
	_, err = k.ciRerun(ctx, id, rec, names, store.CIRerunReasonNoRunner)
	return err
}
