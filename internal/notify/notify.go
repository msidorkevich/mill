// Package notify delivers the on_event hook: once per task status change of interest
// (blocked, failed, verified, landed) and once per new "Needs you" item, across every mill
// process that shares the store.
package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/skiptest"
	"github.com/msidorkevich/mill/internal/store"
)

// Options configures Deliver.
type Options struct {
	// Stderr receives the report of a failing hook; nil discards it.
	Stderr io.Writer
	// Now is the clock hook runs are timed with; nil means time.Now.
	Now func() time.Time
	// Needs configures needs.Compute for the Needs-you pass.
	Needs needs.Options
	// Claimer holds the on_event claim while Deliver runs. Zero means one claimer for this
	// process, so a claim left by a failed Deliver is taken back by the next one. Concurrent
	// Deliver calls of one process must pass distinct claimers.
	Claimer store.Claimer
}

// processClaimer is the claimer Deliver uses when Options names none.
var processClaimer = sync.OnceValue(func() store.Claimer { return store.NewClaimer("on_event") })

// Deliver runs the on_event hook of cfg for the repository at root: for each task-status
// event to blocked, failed, verified or landed since the last delivery, in seq order, and for
// each Needs-you item not reported yet. With on_event unset it clears the delivery state and
// does nothing else, so setting on_event later replays no history. When another live process
// holds the delivery claim it returns nil: that process delivers. A failing hook is recorded
// and reported on Stderr by the hook runner and does not stop delivery; the returned error
// covers only store and encoding failures.
func Deliver(ctx context.Context, s *store.Store, cfg config.Config, root string, opts Options) error {
	if cfg.OnEvent == "" {
		return s.ResetEventHook(ctx, root)
	}
	holder := opts.Claimer
	if holder.Owner == "" {
		holder = processClaimer()
	}
	claim, ok, err := s.ClaimEventHookRange(ctx, root, holder)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	run := hook.Runner{Store: s, Cfg: cfg, Root: root, Stderr: opts.Stderr, Now: opts.Now}
	if claim.Initialized {
		// on_event was just set: what needs the operator now is history, not news.
		return startNeeds(ctx, s, cfg, root, holder, run, opts.Needs)
	}
	for _, ev := range claim.Events {
		var err error
		switch ev.Kind {
		case "run-died":
			err = deliverRunDied(ctx, s, cfg, run, ev)
		default:
			err = deliverStatus(ctx, s, cfg, run, ev)
		}
		if err != nil {
			return err
		}
	}
	if err := deliverNeeds(ctx, s, cfg, root, holder, run, opts.Needs); err != nil {
		return err
	}
	return s.AdvanceEventHookCursor(ctx, root, holder, claim.To)
}

// startNeeds records the current Needs-you keys as reported without running the hook. The
// cursor was just set and nothing is claimed, so it claims again to record them.
func startNeeds(ctx context.Context, s *store.Store, cfg config.Config, root string, holder store.Claimer, run hook.Runner, nopts needs.Options) error {
	claim, ok, err := s.ClaimEventHookRange(ctx, root, holder)
	if err != nil {
		return err
	}
	if !ok {
		// Another process took the claim first; it records the keys itself.
		return nil
	}
	if err := deliverNeeds(ctx, s, cfg, root, holder, run, nopts); err != nil {
		return err
	}
	// Events appended since the cursor was set are news: leave them to the next delivery.
	return s.AdvanceEventHookCursor(ctx, root, holder, claim.From)
}

// deliverStatus runs the hook for a task-status event when its status is one on_event
// reports.
func deliverStatus(ctx context.Context, s *store.Store, cfg config.Config, run hook.Runner, ev store.Event) error {
	var d store.TaskStatusData
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		return fmt.Errorf("decode task-status event %d of %s for on_event: %w; the event data is corrupt, check the mill database", ev.Seq, ev.TaskID, err)
	}
	switch d.Status {
	case store.TaskBlocked, store.TaskFailed, store.TaskVerified, store.TaskLanded:
	default:
		return nil
	}
	doc, err := hook.EventDocument(ctx, s, cfg, d.Status, ev.GoalID, ev.TaskID, nil)
	if err != nil {
		return fmt.Errorf("on_event for event %d: %w; check the mill database and retry", ev.Seq, err)
	}
	// The status and reason the event reports, not those the task has moved on to since; the
	// task row's reason stands in when the event carries none for the status it still has.
	if d.Reason != "" || doc.Status != d.Status {
		doc.Reason = d.Reason
	}
	doc.Status = d.Status
	_, err = run.Run(ctx, d.Status, doc.GoalID, ev.TaskID, doc)
	return err
}

// deliverRunDied runs the run_died hook for a run-died event: its goal, the stop time and the
// tail of the run log.
func deliverRunDied(ctx context.Context, s *store.Store, cfg config.Config, run hook.Runner, ev store.Event) error {
	var d store.RunDiedData
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		return fmt.Errorf("decode run-died event %d of %s for on_event: %w; the event data is corrupt, check the mill database", ev.Seq, ev.GoalID, err)
	}
	doc, err := hook.EventDocument(ctx, s, cfg, hook.EventRunDied, ev.GoalID, "", nil)
	if err != nil {
		return fmt.Errorf("on_event for event %d: %w; check the mill database and retry", ev.Seq, err)
	}
	stopped := d.StoppedAt
	if t, err := time.Parse(time.RFC3339, d.StoppedAt); err == nil {
		stopped = t.UTC().Format("2006-01-02 15:04 UTC")
	}
	doc.Reason = fmt.Sprintf("the run (pid %d) stopped at %s", d.PID, stopped)
	if len(d.LogTail) > 0 {
		doc.Reason += "\n" + strings.Join(d.LogTail, "\n")
	}
	_, err = run.Run(ctx, hook.EventRunDied, ev.GoalID, "", doc)
	return err
}

// deliverNeeds runs the hook for each Needs-you item whose key is not reported yet, then
// records the current keys as reported. When no keys were ever recorded (on_event was just
// set) it records them without running the hook. holder must hold the on_event claim.
func deliverNeeds(ctx context.Context, s *store.Store, cfg config.Config, root string, holder store.Claimer, run hook.Runner, nopts needs.Options) error {
	reported, started, err := s.ReportedNeeds(ctx, root)
	if err != nil {
		return err
	}
	items, err := needs.Compute(ctx, s, nopts)
	if err != nil {
		return fmt.Errorf("list the Needs-you items of %s for on_event: %w; fix the cause and retry", root, err)
	}
	keys := make([]string, 0, len(items))
	for _, it := range items {
		if it.Info {
			continue // mill is handling it: nothing to tell the operator
		}
		k := Key(it)
		if slices.Contains(keys, k) {
			continue
		}
		keys = append(keys, k)
		if !started || slices.Contains(reported, k) {
			continue
		}
		if err := deliverItem(ctx, s, cfg, run, it, k); err != nil {
			return err
		}
	}
	return s.SetReportedNeeds(ctx, root, holder, keys)
}

// deliverItem runs the needs_you hook for it.
func deliverItem(ctx context.Context, s *store.Store, cfg config.Config, run hook.Runner, it needs.Item, key string) error {
	item := &hook.Item{Kind: it.Kind, Text: it.Subject() + ": " + it.What, Command: it.Command, Key: key, PRURL: it.PRURL}
	var doc hook.Document
	if it.GoalID == "" && it.TaskID == "" {
		// An item of no goal (a notes PR): the document carries only the item.
		doc = hook.Document{Schema: hook.Schema, Event: hook.EventNeedsYou, Remote: cfg.Remote, BaseBranch: cfg.BaseBranch,
			StackPosition: 1, SkippedTests: []skiptest.Skip{}, MergeFirst: []hook.MergeFirst{}, Item: item}
	} else {
		var err error
		doc, err = hook.EventDocument(ctx, s, cfg, hook.EventNeedsYou, it.GoalID, it.TaskID, item)
		if err != nil {
			return fmt.Errorf("on_event for Needs-you item %q: %w; check the mill database and retry", key, err)
		}
	}
	_, err := run.Run(ctx, hook.EventNeedsYou, it.GoalID, it.TaskID, doc)
	return err
}

// Key identifies a Needs-you item across passes: its kind, goal, task and what to do.
func Key(it needs.Item) string {
	return it.Kind + "|" + it.GoalID + "|" + it.TaskID + "|" + it.What
}
