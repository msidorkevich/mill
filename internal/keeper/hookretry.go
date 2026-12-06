package keeper

import (
	"context"
	"fmt"
	"slices"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

// HookRetry is a failed publish hook the pass ran again.
type HookRetry struct {
	TaskID string `json:"task_id"`
	OK     bool   `json:"ok"`
	// PRURL is the PR link the hook printed when it succeeded; empty when it printed none.
	PRURL string `json:"pr_url,omitempty"`
	// Reason is why the retry failed; empty when OK.
	Reason string `json:"reason,omitempty"`
}

// hookRetryFailed re-runs, once, the publish hook of every published task in scope whose
// latest publish hook failed and opened no PR (hook.PublishFailure), under the task's claim. A
// task claimed elsewhere is reported as busy. The outcome of each retry is recorded in
// Result.HookRetries; a hook that fails again does not fail the pass. A task this pass
// published or re-published is left alone: its hook has just run.
func (k *keeper) hookRetryFailed(ctx context.Context) error {
	ran := k.hookRetryRanThisPass()
	tasks, err := k.Store.TaskSummaries(ctx, store.TaskPublished)
	if err != nil {
		return fmt.Errorf("list the published tasks to retry their failed publish hooks: %w", err)
	}
	for _, ts := range tasks {
		if g, _ := store.SplitTaskID(ts.ID); k.Goal != "" && g != k.Goal {
			continue
		}
		if (len(k.Tasks) > 0 && !slices.Contains(k.Tasks, ts.ID)) || ran[ts.ID] {
			continue
		}
		if _, failed, err := k.hookRetryDue(ctx, ts.ID); err != nil {
			return err
		} else if !failed {
			continue
		}
		if err := k.claims().WithClaim(ctx, ts.ID, store.TaskPublished, func() error {
			// Read again under the claim: another process may have re-run it meanwhile.
			if _, failed, err := k.hookRetryDue(ctx, ts.ID); err != nil || !failed {
				return err
			}
			return k.hookRetryRun(ctx, ts.ID)
		}); err != nil {
			return err
		}
	}
	return nil
}

// hookRetryRanThisPass is the set of tasks the pass published or re-published so far.
func (k *keeper) hookRetryRanThisPass() map[string]bool {
	ran := map[string]bool{}
	for _, p := range k.res.Sync.Republished {
		ran[p.TaskID] = true
	}
	for _, p := range k.res.Republished {
		ran[p.TaskID] = true
	}
	for _, p := range k.res.Queue.Published {
		ran[p.TaskID] = true
	}
	return ran
}

// hookRetryDue reports whether the latest publish hook of task id failed and opened no PR.
func (k *keeper) hookRetryDue(ctx context.Context, id string) (string, bool, error) {
	evs, err := k.Store.TaskEvents(ctx, id)
	if err != nil {
		return "", false, fmt.Errorf("read the events of %s to see whether its publish hook failed: %w", id, err)
	}
	reason, failed, err := hook.PublishFailure(evs)
	if err != nil {
		return "", false, fmt.Errorf("%s: %w; check the mill database", id, err)
	}
	return reason, failed, nil
}

// hookRetryRun runs the publish hook of the claimed task id with a fresh document, as
// `mill hook run` does, and records the outcome in Result.HookRetries.
func (k *keeper) hookRetryRun(ctx context.Context, id string) error {
	if err := k.claims().Activity(ctx, id, "publish hook"); err != nil {
		return err
	}
	k.claims().Logf("%s: the publish hook failed earlier; running it again", id)
	retry := HookRetry{TaskID: id}
	defer func() { k.res.HookRetries = append(k.res.HookRetries, retry) }()
	goalID, _ := store.SplitTaskID(id)
	doc, err := hook.Build(ctx, k.Store, k.Cfg, k.Paths.Root, id, hook.EventPublish, "")
	if err != nil {
		retry.Reason = err.Error()
		return nil
	}
	r := hook.Runner{Store: k.Store, Cfg: k.Cfg, Root: k.Paths.Root, Stderr: k.Stderr, Now: k.Now}
	res, err := r.Run(ctx, hook.EventPublish, goalID, id, doc)
	switch {
	case err != nil:
		retry.Reason = err.Error()
	case res.Skipped:
		retry.Reason = "hook on_publish is not configured; set it in .mill/config.toml"
	case res.Failed():
		// The run is recorded; read the reason back as Needs shows it.
		reason, _, rerr := k.hookRetryDue(ctx, id)
		if rerr != nil {
			return rerr
		}
		if reason == "" {
			reason = fmt.Sprintf("exit %d", res.ExitCode)
		}
		retry.Reason = reason
	default:
		retry.OK = true
		retry.PRURL = hook.PRURL(res.Tail)
	}
	return nil
}
