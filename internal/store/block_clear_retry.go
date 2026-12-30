package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// RetryClearedBlock retries blocked task id whose clear condition (see SetBlockClear) is
// exactly want and has come true, in one transaction. It returns false and changes nothing
// when the task is no longer blocked or its condition is not want: another process cleared or
// replaced the block meanwhile.
//
// A task blocked by a failed publish goes back to verified with its approval at its latest
// attempt, as RestorePublishBlocked does. A task whose condition is ClearCIGreen goes to
// ci-green with its approval and published branch kept, but only while its published SHA
// still equals want.Ref; otherwise it returns false and changes nothing. Any other task goes
// back to pending with its approval left as it was. A blocked goal with no blocked task left
// is unblocked (see unblockGoalTx). The reason becomes "cleared: <kind> <ref>", the clear condition is emptied, and a task-status
// event and a retry operator action with origin auto are recorded.
func (s *Store) RetryClearedBlock(ctx context.Context, id string, want BlockClear) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("retry cleared task %s: %w", id, err)
	}
	defer tx.Rollback()
	var status string
	var got BlockClear
	var mark int
	var repo Repo
	err = tx.QueryRowContext(ctx, `SELECT status, clear_kind, clear_ref, clear_free, publish_blocked, repo_root, repo_remote
		FROM tasks WHERE id = ?`, id).
		Scan(&status, &got.Kind, &got.Ref, &got.Free, &mark, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("retry cleared task %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return false, fmt.Errorf("retry cleared task %s: read its status: %w", id, err)
	}
	if err := s.otherRepo("task", id, repo); err != nil {
		return false, fmt.Errorf("retry cleared task %s: %w", id, err)
	}
	if status != TaskBlocked || got != want {
		return false, nil
	}
	reason := strings.TrimSpace("cleared: " + want.Kind + " " + want.Ref)
	to := TaskPending
	switch {
	case want.Kind == ClearCIGreen:
		// Green CI clears only the head whose CI failed: a task published again since then
		// waits for the CI of its new head.
		var published string
		err := tx.QueryRowContext(ctx, `SELECT published_sha FROM branches WHERE task_id = ?`, id).Scan(&published)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("retry cleared task %s: read its published commit: %w", id, err)
		}
		if published == "" || published != want.Ref {
			return false, nil
		}
		to = TaskCIGreen
	case mark > 0:
		to = TaskVerified
	}
	_, goalID, err := s.setTaskStatusTx(ctx, tx, id, to, "", reason, statusOpts{})
	if err != nil {
		return false, fmt.Errorf("retry cleared task %s: %w", id, err)
	}
	if to == TaskVerified {
		// The recorded attempt is the floor, for a task with no attempt rows.
		var attempt int
		if err := tx.QueryRowContext(ctx, `SELECT MAX(COALESCE(MAX(n), 0), ?) FROM attempts WHERE task_id = ?`,
			mark, id).Scan(&attempt); err != nil {
			return false, fmt.Errorf("retry cleared task %s: read its latest attempt: %w", id, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET approved_at = COALESCE(approved_at, ?), approved_attempt = ? WHERE id = ?`,
			s.ts(), attempt, id); err != nil {
			return false, fmt.Errorf("retry cleared task %s: restore its approval: %w", id, err)
		}
	}
	if err := s.appendEventTx(ctx, tx, "task-status", goalID, id,
		map[string]string{"status": to, "phase": "", "reason": reason}); err != nil {
		return false, err
	}
	if goalID != "" {
		if err := s.appendEventTx(ctx, tx, "operator-action", goalID, id, OperatorActionData{
			Action: OpRetry, Origin: OpOriginAuto, Task: id, Detail: reason,
		}); err != nil {
			return false, fmt.Errorf("retry cleared task %s: record the retry: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("retry cleared task %s: %w", id, err)
	}
	return true, nil
}
