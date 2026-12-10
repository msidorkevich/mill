package store

import (
	"context"
	"fmt"
)

// StartRun sets task id running in phase and records a task-status event. For a fixer
// (fixer set) on a verified or published task it records that status as the task's
// return_status in the same transaction, so that RecoverInterrupted puts it back there
// (approval and branch kept) when the fixer's process is killed; EndFixerRun clears it.
// Otherwise it clears any return_status a run left behind.
func (s *Store) StartRun(ctx context.Context, id, phase string, fixer bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("start a run of task %s: %w", id, err)
	}
	defer tx.Rollback()
	_, g, err := s.setTaskStatusTx(ctx, tx, id, TaskRunning, phase, "", statusOpts{startRun: true, fixer: fixer})
	if err != nil {
		return err
	}
	if err := s.appendEventTx(ctx, tx, "task-status", g, id,
		map[string]string{"status": TaskRunning, "phase": phase, "reason": ""}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("start a run of task %s: %w", id, err)
	}
	return nil
}

// EndFixerRun is SetTaskStatus for the status a fixer run ends in: a task leaving running
// also has its return_status cleared, in the same transaction as the status (and, for
// pending, the approval).
func (s *Store) EndFixerRun(ctx context.Context, id, status, phase, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("set status of task %s: %w", id, err)
	}
	defer tx.Rollback()
	_, g, err := s.setTaskStatusTx(ctx, tx, id, status, phase, reason,
		statusOpts{clearApprovalOnPending: true, approvalReason: "task set pending: " + reason, clearReturn: true})
	if err != nil {
		return err
	}
	if err := s.appendEventTx(ctx, tx, "task-status", g, id,
		map[string]string{"status": status, "phase": phase, "reason": reason}); err != nil {
		return err
	}
	return tx.Commit()
}

// FixerRequestChanges is RequestChanges for a fixer run: the task goes back to pending with
// the findings of attempt recorded, and its return_status and approval are cleared in the
// same transaction as the status, since the fixer run ended.
func (s *Store) FixerRequestChanges(ctx context.Context, id string, attempt int, findings any, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("request changes on %s: %w", id, err)
	}
	defer tx.Rollback()
	var g string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(goal_id, '') FROM tasks WHERE id = ?`, id).Scan(&g); err != nil {
		return fmt.Errorf("task %s: %w", id, err)
	}
	if err := s.appendEventTx(ctx, tx, "attempt-findings", g, id,
		map[string]any{"attempt": attempt, "findings": findings}); err != nil {
		return err
	}
	if _, _, err := s.setTaskStatusTx(ctx, tx, id, TaskPending, "", reason,
		statusOpts{clearApprovalOnPending: true, approvalReason: "changes requested: " + reason, clearReturn: true}); err != nil {
		return err
	}
	if err := s.appendEventTx(ctx, tx, "task-status", g, id,
		map[string]string{"status": TaskPending, "phase": "", "reason": reason}); err != nil {
		return err
	}
	return tx.Commit()
}
