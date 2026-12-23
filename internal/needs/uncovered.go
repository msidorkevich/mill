package needs

import (
	"context"
	"strings"

	"github.com/msidorkevich/mill/internal/blockclear"
	"github.com/msidorkevich/mill/internal/store"
)

// KindUncovered is a goal with unfinished work (Unfinished) that no live `mill run` covers:
// nothing carries the work on until a run starts.
const KindUncovered = "uncovered"

// UncoveredCommand is the command that starts a run covering goal g, with tasks: `mill run
// <goal> --retry-blocked`, which also retries the goal's blocked tasks, so a block whose
// condition has cleared is picked up. When a task of g is blocked until another task or goal
// lands, it is `mill run <goal>`: retrying that task now only blocks it again, and the live run
// retries it once the work lands.
func UncoveredCommand(ctx context.Context, s *store.Store, g store.Goal, tasks []store.Task) (string, error) {
	for _, t := range tasks {
		if t.Status != store.TaskBlocked && t.Status != store.TaskFailed {
			continue
		}
		c, err := clearOf(ctx, s, t)
		if err != nil {
			return "", err
		}
		if c.Kind == store.ClearTaskLands || c.Kind == store.ClearGoalLands {
			return "mill run " + g.ID, nil
		}
	}
	return "mill run " + g.ID + " --retry-blocked", nil
}

// Unfinished reports whether goal g, with tasks, has work a live `mill run` carries on: a
// pending or running task, a published task waiting to land, or a blocked or failed task whose
// block clears by itself (blockclear.SelfClearing). A draft, done or landed goal has none.
func Unfinished(ctx context.Context, s *store.Store, g store.Goal, tasks []store.Task) (bool, error) {
	if !runnable(g.Status) {
		return false, nil
	}
	for _, t := range tasks {
		switch {
		case t.Status == store.TaskPending, t.Status == store.TaskRunning, store.IsPublished(t.Status):
			return true, nil
		case t.Status == store.TaskBlocked, t.Status == store.TaskFailed:
			c, err := clearOf(ctx, s, t)
			if err != nil {
				return false, err
			}
			if blockclear.SelfClearing(c) {
				return true, nil
			}
		}
	}
	return false, nil
}

// offersRun reports whether items already offer a `mill run` of goalID (a run-goal, stuck or
// decide item): that run covers the goal, so an uncovered item would repeat it.
func offersRun(items []Item, goalID string) bool {
	for _, it := range items {
		if it.GoalID == goalID && (it.Command == "mill run "+goalID || strings.HasPrefix(it.Command, "mill run "+goalID+" ")) {
			return true
		}
	}
	return false
}

// uncoveredItem is the uncovered item of goal g; ok is false when g has no unfinished work or a
// live `mill run` covers it, or the run lock was not probed (opts.Root
// is "").
func uncoveredItem(ctx context.Context, s *store.Store, opts Options, g store.Goal, tasks []store.Task) (it Item, ok bool, err error) {
	if opts.Root == "" || (opts.RunGoals != nil && opts.RunGoals(g.ID)) {
		return Item{}, false, nil
	}
	unfinished, err := Unfinished(ctx, s, g, tasks)
	if err != nil || !unfinished {
		return Item{}, false, err
	}
	cmd, err := UncoveredCommand(ctx, s, g, tasks)
	if err != nil {
		return Item{}, false, err
	}
	return Item{Kind: KindUncovered, GoalID: g.ID, Title: g.Title,
		What:    "unfinished work and no live mill run covers this goal",
		Command: cmd}, true, nil
}
