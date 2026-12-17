package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ErrTaskRejected is returned when an operation refuses a rejected task (held by itself).
var ErrTaskRejected = errors.New("the task was rejected")

// ErrTaskHeld is returned when an operation refuses a task held by a rejected dependency.
var ErrTaskHeld = errors.New("the task is on hold")

// heldTaskTx reads the status, hold and goal of task id inside tx, refusing a task of another
// repository.
func (s *Store) heldTaskTx(ctx context.Context, tx *sql.Tx, id string) (status, heldBy, goalID string, err error) {
	var repo Repo
	err = tx.QueryRowContext(ctx, `SELECT status, held_by, COALESCE(goal_id, ''), repo_root, repo_remote FROM tasks WHERE id = ?`, id).
		Scan(&status, &heldBy, &goalID, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", fmt.Errorf("task %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return "", "", "", fmt.Errorf("task %s: %w", id, err)
	}
	if err := s.otherRepo("task", id, repo); err != nil {
		return "", "", "", err
	}
	return status, heldBy, goalID, nil
}

// setHoldTx records the hold of task id: the rejected task holding it and the status it goes
// back to on release (both empty when it is not held).
func setHoldTx(ctx context.Context, tx *sql.Tx, id, heldBy, returnStatus string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET held_by = ?, return_status = ? WHERE id = ?`,
		heldBy, returnStatus, id); err != nil {
		return fmt.Errorf("task %s: record its hold: %w", id, err)
	}
	return nil
}

// rejectedAncestorTx returns the nearest task id depends on, directly or transitively, that
// is rejected (blocked and held by itself); "" when there is none.
func rejectedAncestorTx(ctx context.Context, tx *sql.Tx, id string) (string, error) {
	anc, err := taskGraphWalk(ctx, tx, id, `SELECT depends_on FROM deps WHERE task_id = ? ORDER BY rowid`)
	if err != nil {
		return "", fmt.Errorf("task %s: read its dependencies: %w", id, err)
	}
	for _, a := range anc {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE id = ? AND status = ? AND held_by = id`,
			a, TaskBlocked).Scan(&n); err != nil {
			return "", fmt.Errorf("task %s: read %s: %w", id, a, err)
		}
		if n > 0 {
			return a, nil
		}
	}
	return "", nil
}

// ReopenRejected undoes the rejection of task id, in one transaction: the task goes back to
// pending (its branch is kept) and every task it held is released, back to the status it
// had (verified or published, see IsPublished) or else pending. A released task that still has another
// rejected dependency is held by that one instead. Each change records a task-status event.
// It returns the released ids. A task that is not rejected (blocked and held by itself) is
// refused and nothing changes.
func (s *Store) ReopenRejected(ctx context.Context, id string) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("reopen %s: %w", id, err)
	}
	defer tx.Rollback()
	status, heldBy, goalID, err := s.heldTaskTx(ctx, tx, id)
	if err != nil {
		return nil, fmt.Errorf("reopen %s: %w", id, err)
	}
	if status != TaskBlocked || heldBy != id {
		return nil, fmt.Errorf("reopen %s: the task is not rejected (status %s, held_by %q): only a rejected task is reopened; nothing was changed",
			id, status, heldBy)
	}
	reason := "reopened after its rejection"
	if _, _, err := s.setTaskStatusTx(ctx, tx, id, TaskPending, "", reason,
		statusOpts{clearApprovalOnPending: true, approvalReason: reason}); err != nil {
		return nil, fmt.Errorf("reopen %s: %w", id, err)
	}
	if err := setHoldTx(ctx, tx, id, "", ""); err != nil {
		return nil, fmt.Errorf("reopen %s: %w", id, err)
	}
	if err := s.appendEventTx(ctx, tx, "task-status", goalID, id,
		map[string]string{"status": TaskPending, "phase": "", "reason": reason}); err != nil {
		return nil, err
	}
	type heldTask struct{ id, returnStatus string }
	rows, err := tx.QueryContext(ctx, `SELECT id, return_status FROM tasks WHERE held_by = ? ORDER BY rowid`, id)
	if err != nil {
		return nil, fmt.Errorf("reopen %s: list the tasks it held: %w", id, err)
	}
	var held []heldTask
	for rows.Next() {
		var h heldTask
		if err := rows.Scan(&h.id, &h.returnStatus); err != nil {
			rows.Close()
			return nil, fmt.Errorf("reopen %s: list the tasks it held: %w", id, err)
		}
		held = append(held, h)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("reopen %s: list the tasks it held: %w", id, err)
	}
	rows.Close()
	var released []string
	for _, h := range held {
		anc, err := rejectedAncestorTx(ctx, tx, h.id)
		if err != nil {
			return nil, fmt.Errorf("reopen %s: %w", id, err)
		}
		to, why, holder, ret := TaskPending, fmt.Sprintf("released: dependency %s was reopened", id), "", ""
		if anc != "" {
			to, why, holder, ret = TaskBlocked, onHoldReason(anc), anc, h.returnStatus
		} else if h.returnStatus == TaskVerified || IsPublished(h.returnStatus) {
			to = h.returnStatus
		}
		_, g, err := s.setTaskStatusTx(ctx, tx, h.id, to, "", why, statusOpts{})
		if err != nil {
			return nil, fmt.Errorf("reopen %s: release %s: %w", id, h.id, err)
		}
		if err := setHoldTx(ctx, tx, h.id, holder, ret); err != nil {
			return nil, fmt.Errorf("reopen %s: %w", id, err)
		}
		if err := s.appendEventTx(ctx, tx, "task-status", g, h.id,
			map[string]string{"status": to, "phase": "", "reason": why}); err != nil {
			return nil, err
		}
		if anc == "" {
			released = append(released, h.id)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("reopen %s: %w", id, err)
	}
	return released, nil
}

// RetryTask puts one blocked or failed task that is not held back to pending, as
// ResetGoalTasks resets a task, with a task-status event. A rejected task is refused with
// ErrTaskRejected, a task held by a rejected dependency with ErrTaskHeld, a task in any other
// status with an error naming it; nothing changes then.
func (s *Store) RetryTask(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("retry %s: %w", id, err)
	}
	defer tx.Rollback()
	status, heldBy, goalID, err := s.heldTaskTx(ctx, tx, id)
	if err != nil {
		return fmt.Errorf("retry %s: %w", id, err)
	}
	switch {
	case heldBy == id:
		return fmt.Errorf("retry %s: %w: reopen it instead", id, ErrTaskRejected)
	case heldBy != "":
		return fmt.Errorf("retry %s: %w by the rejected dependency %s: reopen %s to release it", id, ErrTaskHeld, heldBy, heldBy)
	case status != TaskBlocked && status != TaskFailed:
		return fmt.Errorf("retry %s: the task is %s: only a blocked or failed task is retried; nothing was changed", id, status)
	}
	if err := s.retryTaskTx(ctx, tx, goalID, id, "retried"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("retry %s: %w", id, err)
	}
	return nil
}

// RetryTasks puts those of the tasks ids that are blocked or failed, and neither rejected nor
// held by a rejected dependency, back to pending with reason, in one transaction, as RetryTask
// does. It returns them.
func (s *Store) RetryTasks(ctx context.Context, ids []string, reason string) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("retry tasks: %w", err)
	}
	defer tx.Rollback()
	var retried []string
	for _, id := range ids {
		status, heldBy, goalID, err := s.heldTaskTx(ctx, tx, id)
		if err != nil {
			return nil, fmt.Errorf("retry %s: %w", id, err)
		}
		if heldBy != "" || (status != TaskBlocked && status != TaskFailed) {
			continue
		}
		if err := s.retryTaskTx(ctx, tx, goalID, id, reason); err != nil {
			return nil, err
		}
		retried = append(retried, id)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("retry tasks: %w", err)
	}
	return retried, nil
}

// retryTaskTx puts task id of goal goalID back to pending and clears its approval. A blocked
// goal goes back to approved with an empty reason and a goal-status event: its block named
// the task now retried, and a stale block would keep `mill goal show` saying it is blocked.
func (s *Store) retryTaskTx(ctx context.Context, tx *sql.Tx, goalID, id, reason string) error {
	if _, _, err := s.setTaskStatusTx(ctx, tx, id, TaskPending, "", reason, statusOpts{}); err != nil {
		return fmt.Errorf("retry %s: %w", id, err)
	}
	if err := s.appendEventTx(ctx, tx, "task-status", goalID, id,
		map[string]string{"status": TaskPending, "phase": "", "reason": reason}); err != nil {
		return err
	}
	if err := s.clearApprovalTx(ctx, tx, goalID, id, reason); err != nil {
		return err
	}
	if goalID == "" {
		return nil
	}
	var goalStatus string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM goals WHERE id = ?`, goalID).Scan(&goalStatus); err != nil {
		return fmt.Errorf("retry %s: read the status of goal %s: %w", id, goalID, err)
	}
	if goalStatus != GoalBlocked {
		return nil
	}
	if err := s.setGoalStatusTx(ctx, tx, goalID, GoalApproved, ""); err != nil {
		return fmt.Errorf("retry %s: set goal %s approved: %w", id, goalID, err)
	}
	return nil
}
