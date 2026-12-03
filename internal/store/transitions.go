package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// taskTransitions is the single table of allowed task-status changes, from status to the
// statuses it may become. Writing a task's current status again is always allowed and is not
// listed. Every status write in this package goes through setTaskStatusTx, which refuses a
// change not listed here.
var taskTransitions = map[string][]string{
	TaskPending: {
		TaskRunning, // a run starts
		TaskBlocked, // the scheduler blocks it before it runs; a rejected dependency holds it
		TaskDropped, // dropped before it ever ran
	},
	TaskRunning: {
		TaskPending,  // interrupted, recovered, paused for a limit or an expired login
		TaskVerified, // the pipeline verified it
		TaskFailed,   // the pipeline failed
		TaskBlocked,  // the pipeline blocked it; a rejected dependency holds it
	},
	TaskVerified: {
		TaskRunning,   // a fixer runs on it again
		TaskPublished, // published for review
		TaskLanded,    // landing detected
		TaskBlocked,   // a restack conflicted; rejected; a rejected dependency holds it
		TaskPending,   // changes requested; retried
	},
	TaskPublished: {
		TaskRunning,  // the CI fixer runs on it
		TaskVerified, // a fixer verified its new code, before it is published again
		TaskLanded,   // landing detected
		TaskBlocked,  // a restack conflicted; rejected; a rejected dependency holds it
		TaskPending,  // changes requested; retried
	},
	TaskBlocked: {
		TaskPending,   // retried
		TaskRunning,   // a fixer runs on it
		TaskVerified,  // a restack succeeded, restoring the status it had
		TaskPublished, // a restack succeeded, restoring the status it had
		TaskFailed,    // a run on it failed
		TaskDropped,   // dropped by the operator
		TaskLanded,    // sync found the published branch of a restack-blocked task merged
	},
	TaskFailed: {
		TaskPending, // retried
		TaskRunning, // run again
		TaskBlocked, // a rejected dependency holds it
	},
	TaskLanded:  nil,
	TaskDropped: nil,
}

// seedingOnlyTransitions are status changes no harness code makes, which tests across the
// repository still use to seed a task's status with SetTaskStatus straight from where
// CreateTask leaves it. It is temporary: it exists only until those tests seed through
// storetest.SetStatus, which walks legal transitions instead. LegalTaskTransition accepts
// these; NextTaskStatuses and TaskStatusPath do not.
var seedingOnlyTransitions = map[string][]string{
	TaskPending:  {TaskVerified, TaskPublished, TaskLanded, TaskFailed},
	TaskRunning:  {TaskLanded},
	TaskVerified: {TaskFailed},
	TaskLanded:   {TaskVerified, TaskPending},
}

// LegalTaskTransition reports whether a task may change status from from to to. A write of
// the status a task already has is always legal.
func LegalTaskTransition(from, to string) bool {
	if from == to {
		return true
	}
	for _, s := range taskTransitions[from] {
		if s == to {
			return true
		}
	}
	for _, s := range seedingOnlyTransitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// NextTaskStatuses returns the statuses a task in status from may become, in table order,
// excluding the seeding-only transitions. The result is a copy the caller may change.
func NextTaskStatuses(from string) []string {
	return append([]string(nil), taskTransitions[from]...)
}

// TaskStatusPath returns the shortest list of statuses to set, one after another, to take a
// task from status from to status to through allowed transitions (seeding-only ones
// excluded). The list ends in to; it is empty when from equals to. Among paths of the same
// length, the one that comes first in table order wins.
func TaskStatusPath(from, to string) ([]string, error) {
	if _, ok := taskTransitions[from]; !ok {
		return nil, fmt.Errorf("unknown task status %q; use one of the statuses in the transition table", from)
	}
	if _, ok := taskTransitions[to]; !ok {
		return nil, fmt.Errorf("unknown task status %q; use one of the statuses in the transition table", to)
	}
	if from == to {
		return []string{}, nil
	}
	prev := map[string]string{from: ""}
	queue := []string{from}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range NextTaskStatuses(cur) {
			if _, seen := prev[next]; seen {
				continue
			}
			prev[next] = cur
			if next == to {
				var path []string
				for s := to; s != from; s = prev[s] {
					path = append([]string{s}, path...)
				}
				return path, nil
			}
			queue = append(queue, next)
		}
	}
	return nil, fmt.Errorf("no chain of allowed transitions connects task status %s to %s", from, to)
}

// statusOpts are the options of setTaskStatusTx.
type statusOpts struct {
	// clearApprovalOnPending clears the task's approval, recording approvalReason, when the
	// new status is pending.
	clearApprovalOnPending bool
	goalID                 string
	approvalReason         string
}

// setTaskStatusTx changes task id's status, phase and reason inside tx, after checking that
// the change is an allowed transition. It returns the status the task had. A refused change
// leaves the row unchanged; the caller records its own event only after this succeeds.
func (s *Store) setTaskStatusTx(ctx context.Context, tx *sql.Tx, id, to, phase, reason string, opts statusOpts) (string, error) {
	var from string
	err := tx.QueryRowContext(ctx, `SELECT status FROM tasks WHERE id = ?`, id).Scan(&from)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("task %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("task %s: read its status: %w", id, err)
	}
	if !LegalTaskTransition(from, to) {
		return from, fmt.Errorf("task %s: cannot change status from %s to %s: not an allowed transition; nothing was changed", id, from, to)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE tasks SET status = ?, phase = ?, reason = ?, updated_at = ? WHERE id = ?`,
		to, phase, reason, s.ts(), id); err != nil {
		return from, fmt.Errorf("task %s: set status %s: %w", id, to, err)
	}
	if opts.clearApprovalOnPending && to == TaskPending {
		if err := s.clearApprovalTx(ctx, tx, opts.goalID, id, opts.approvalReason); err != nil {
			return from, err
		}
	}
	return from, nil
}
