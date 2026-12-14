package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// opsRecordedVersion is the schema version that added goals.ops_recorded.
const opsRecordedVersion = 24

// OpOriginEnv names the environment variable that tells a mill command where an operator
// action came from (one of the OpOrigin constants).
const OpOriginEnv = "MILL_ORIGIN"

// Origins of an operator action.
const (
	OpOriginCLI       = "cli"
	OpOriginDashboard = "dashboard"
	OpOriginForge     = "forge" // the forge marked the pull request comments as confirmed
	OpOriginAuto      = "auto"  // mill acting on its own; recorded only for OpRetry, never counted
)

// Operator actions recorded as operator-action events.
const (
	OpSync       = "sync"
	OpRetry      = "retry"
	OpEdit       = "edit"
	OpPlanEdit   = "plan_edit"
	OpAddTask    = "add_task"
	OpDrop       = "drop"
	OpRebase     = "rebase"
	OpHookRun    = "hook_run"
	OpSendBack   = "send_back"
	OpReject     = "reject"
	OpRunStart   = "run_start"
	OpWatchStart = "watch_start"
	OpKilled     = "killed"
	OpGrant      = "grant"
)

// OpKinds lists every operator action, in a fixed order.
var OpKinds = []string{
	OpSync, OpRetry, OpEdit, OpPlanEdit, OpAddTask, OpDrop, OpRebase, OpHookRun,
	OpSendBack, OpReject, OpRunStart, OpWatchStart, OpKilled, OpGrant,
}

// RecordOperatorAction appends one operator-action event for goalID (and taskID, which may
// be empty). The action must be one of OpKinds and the origin cli, dashboard or forge; origin
// auto is accepted for OpRetry only (mill retrying a task held for a flaky gate once its fix
// landed), and such events are not counted as interventions (see GoalOps).
func (s *Store) RecordOperatorAction(ctx context.Context, goalID, action, origin, taskID, detail string) error {
	if err := checkOperatorAction(goalID, action, origin); err != nil {
		return err
	}
	if _, err := s.AppendEvent(ctx, "operator-action", goalID, taskID, OperatorActionData{
		Action: action, Origin: origin, Task: taskID, Detail: detail,
	}); err != nil {
		return fmt.Errorf("record operator action %s on goal %s: %w", action, goalID, err)
	}
	return nil
}

// checkOperatorAction rejects an operator action RecordOperatorAction may not record.
func checkOperatorAction(goalID, action, origin string) error {
	if goalID == "" {
		return fmt.Errorf("record operator action %q: goal id is empty; pass the goal the action was taken on", action)
	}
	if !slices.Contains(OpKinds, action) {
		return fmt.Errorf("record operator action on goal %s: unknown action %q; use one of %s",
			goalID, action, strings.Join(OpKinds, ", "))
	}
	switch origin {
	case OpOriginCLI, OpOriginDashboard, OpOriginForge:
	case OpOriginAuto:
		if action != OpRetry {
			return fmt.Errorf("record operator action %s on goal %s: origin %q is mill acting on its own, which is recorded only for %s; record %s actions with origin %s, %s or %s",
				action, goalID, origin, OpRetry, action, OpOriginCLI, OpOriginDashboard, OpOriginForge)
		}
	default:
		return fmt.Errorf("record operator action %s on goal %s: unknown origin %q; use %s, %s or %s",
			action, goalID, origin, OpOriginCLI, OpOriginDashboard, OpOriginForge)
	}
	return nil
}
