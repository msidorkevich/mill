package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

// StaleHook is a stale event the pass sent to the status hook for a published child of a
// landed task.
type StaleHook struct {
	TaskID string
	// HeadSHA is the published head the event was sent for.
	HeadSHA string
	OK      bool
	// Reason is why the hook failed; empty when OK.
	Reason string
}

// staleMergeOrder sends the status hook the stale event (hook.EventStale) for every published
// task whose review is still based on the review branch of a landed dependency: it was not
// re-published onto the base branch, so its mill/merge-order status must fail until it is
// (the update event then sets it to success). A hook that fails or is refused is reported and
// sent again by the next pass; one that succeeded for the current base is not sent again. A
// task whose dependencies have not landed gets no event.
func (k *keeper) staleMergeOrder(ctx context.Context) error {
	tasks, err := k.Store.PublishedSummaries(ctx)
	if err != nil {
		return fmt.Errorf("list the published tasks to mark the stale ones failing in merge order: %w", err)
	}
	for _, ts := range tasks {
		if g, _ := store.SplitTaskID(ts.ID); k.Goal != "" && g != k.Goal {
			continue
		}
		if len(k.Tasks) > 0 && !slices.Contains(k.Tasks, ts.ID) {
			continue
		}
		stale, err := k.staleOnLanded(ctx, ts.ID)
		if err != nil {
			return err
		}
		if !stale {
			continue
		}
		if err := k.claims().WithClaim(ctx, ts.ID, ts.Status, func() error {
			// Read again under the claim: the task may have been re-published meanwhile.
			if stale, err := k.staleOnLanded(ctx, ts.ID); err != nil || !stale {
				return err
			}
			return k.staleSend(ctx, ts.ID)
		}); err != nil {
			return err
		}
	}
	return nil
}

// staleOnLanded reports whether task id is published onto the review branch of a landed
// dependency and has no successful stale event since its last publish or update.
func (k *keeper) staleOnLanded(ctx context.Context, id string) (bool, error) {
	if k.Cfg.Status == "" {
		return false, nil
	}
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return false, fmt.Errorf("load the branch of %s to check whether its base landed: %w", id, err)
	}
	if br.PublishedOnto == "" || br.PublishedSHA == "" {
		return false, nil
	}
	deps, err := k.Store.TaskDeps(ctx, id)
	if err != nil {
		return false, fmt.Errorf("read the dependencies of %s: %w", id, err)
	}
	onLanded := false
	for _, d := range deps {
		dt, err := k.Store.GetTask(ctx, d)
		if err != nil {
			return false, fmt.Errorf("load %s, a dependency of %s: %w", d, id, err)
		}
		if dt.Status != store.TaskLanded {
			continue
		}
		db, err := k.Store.GetBranch(ctx, d)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return false, fmt.Errorf("load the branch of %s, a dependency of %s: %w", d, id, err)
		}
		if db.PublishedRef != "" && db.PublishedRef == br.PublishedOnto {
			onLanded = true
			break
		}
	}
	if !onLanded {
		return false, nil
	}
	evs, err := k.Store.TaskEvents(ctx, id)
	if err != nil {
		return false, fmt.Errorf("read the events of %s to see whether its stale event was sent: %w", id, err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != hook.RunEvent {
			continue
		}
		var d struct {
			Event    string `json:"event"`
			ExitCode int    `json:"exit_code"`
			TimedOut bool   `json:"timed_out"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return false, fmt.Errorf("%s: corrupt %s event %d: %w; check the mill database", id, hook.RunEvent, evs[i].Seq, err)
		}
		switch d.Event {
		case hook.EventStale:
			return d.ExitCode != 0 || d.TimedOut, nil
		case hook.EventPublish, hook.EventUpdate:
			return true, nil
		}
	}
	return true, nil
}

// staleSend runs the status hook with the stale event for the claimed task id and reports it.
func (k *keeper) staleSend(ctx context.Context, id string) error {
	if err := k.claims().Activity(ctx, id, "stale merge-order status"); err != nil {
		return err
	}
	sh := StaleHook{TaskID: id}
	defer func() { k.res.StaleHooks = append(k.res.StaleHooks, sh) }()
	fail := func(reason string) {
		sh.Reason = reason
		k.claims().Logf("%s: the stale merge-order status was not set: %s; it is sent again in the next pass", id, reason)
	}
	goalID, _ := store.SplitTaskID(id)
	doc, err := hook.Build(ctx, k.Store, k.Cfg, k.Paths.Root, id, hook.EventStale, "")
	if err != nil {
		fail(err.Error())
		return nil
	}
	sh.HeadSHA = doc.HeadSHA
	r := hook.Runner{Store: k.Store, Cfg: k.Cfg, Root: k.Paths.Root, Stderr: k.Stderr, Now: k.Now}
	res, err := r.Run(ctx, hook.EventStale, goalID, id, doc)
	switch {
	case err != nil:
		fail(err.Error())
	case res.Skipped:
		fail("the status hook is not configured; set `status` in .mill/config.toml")
	case res.Failed():
		reason := fmt.Sprintf("exit %d: %s", res.ExitCode, res.Tail)
		if res.TimedOut {
			reason = fmt.Sprintf("timed out after %s: %s", k.Cfg.HookTimeout.Duration, res.Tail)
		}
		fail(reason)
	default:
		sh.OK = true
		k.claims().Logf("%s: its base landed; merge-order status set to failure at %s until it is re-published", id, doc.HeadSHA)
	}
	return nil
}
