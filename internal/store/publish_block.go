package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// PublishBlockBaseMoved is the cause BlockPublishCause records when a publish was refused
// because the base branch moved.
const PublishBlockBaseMoved = "base-moved"

// publishBlockState is what BlockPublish and RestorePublishBlocked decide on.
type publishBlockState struct {
	status, heldBy  string
	approved        bool
	approvedAttempt int
	mark            int
}

func (s *Store) publishBlockStateTx(ctx context.Context, tx *sql.Tx, id string) (publishBlockState, error) {
	var st publishBlockState
	var repo Repo
	err := tx.QueryRowContext(ctx, `SELECT status, held_by, approved_at IS NOT NULL, COALESCE(approved_attempt, 0),
		publish_blocked, repo_root, repo_remote FROM tasks WHERE id = ?`, id).
		Scan(&st.status, &st.heldBy, &st.approved, &st.approvedAttempt, &st.mark, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return st, fmt.Errorf("task %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return st, fmt.Errorf("task %s: read its state: %w", id, err)
	}
	return st, s.otherRepo("task", id, repo)
}

// BlockPublish blocks a task because publishing its approved, verified attempt failed,
// recording reason and the approved attempt (Task.PublishBlocked). The task's approval is
// left as it is. It takes:
//   - a verified and approved task, whose approval names the attempt (attempt is not used);
//   - a task already blocked this way, whose reason it updates, keeping the recorded attempt;
//   - a blocked task without the mark, when attempt is the approved attempt (> 0): one a
//     failed move of the approved task has just blocked. A held task is not taken.
//
// Pass attempt 0 unless the last case applies. Any other task is refused and left unchanged.
// The task's PublishBlockCause is cleared; BlockPublishCause records one.
func (s *Store) BlockPublish(ctx context.Context, id string, attempt int, reason string) error {
	return s.BlockPublishCause(ctx, id, attempt, reason, "")
}

// BlockPublishCause blocks a task as BlockPublish does and records cause (for example
// PublishBlockBaseMoved, or empty for none) in Task.PublishBlockCause in the same transaction,
// replacing the cause of a task already blocked this way.
func (s *Store) BlockPublishCause(ctx context.Context, id string, attempt int, reason, cause string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("block task %s after a failed publish: %w", id, err)
	}
	defer tx.Rollback()
	st, err := s.publishBlockStateTx(ctx, tx, id)
	if err != nil {
		return fmt.Errorf("block task %s after a failed publish: %w", id, err)
	}
	mark := 0
	switch {
	case st.status == TaskVerified && st.approved:
		mark = st.approvedAttempt
	case st.status == TaskBlocked && st.mark > 0:
		mark = st.mark
	case st.status == TaskBlocked && st.heldBy == "":
		mark = attempt
	}
	if mark <= 0 {
		return fmt.Errorf("block task %s after a failed publish: it is %s (approved: %t, held by %q), but only an approved verified task, or a blocked one whose approved attempt is given, can be blocked this way; nothing was changed, check the task's status", id, st.status, st.approved, st.heldBy)
	}
	_, g, err := s.setTaskStatusTx(ctx, tx, id, TaskBlocked, "", reason, statusOpts{publishBlocked: mark, publishBlockCause: cause})
	if err != nil {
		return fmt.Errorf("block task %s after a failed publish: %w", id, err)
	}
	if err := s.appendEventTx(ctx, tx, "task-status", g, id,
		map[string]string{"status": TaskBlocked, "phase": "", "reason": reason}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("block task %s after a failed publish: %w", id, err)
	}
	return nil
}

// RestorePublishBlocked puts a task blocked by BlockPublish back to verified, without a
// reason, the mark or its cause, and approved at its latest attempt: a resolver or verifier attempt
// may have raised it since the approval. A task without the mark is refused and left
// unchanged.
func (s *Store) RestorePublishBlocked(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("restore publish-blocked task %s: %w", id, err)
	}
	defer tx.Rollback()
	st, err := s.publishBlockStateTx(ctx, tx, id)
	if err != nil {
		return fmt.Errorf("restore publish-blocked task %s: %w", id, err)
	}
	if st.status != TaskBlocked || st.mark <= 0 {
		return fmt.Errorf("restore publish-blocked task %s: it is %s and not blocked by a failed publish; nothing was changed, check the task's status", id, st.status)
	}
	// The recorded attempt is the floor, for a task with no attempt rows.
	var attempt int
	if err := tx.QueryRowContext(ctx, `SELECT MAX(COALESCE(MAX(n), 0), ?) FROM attempts WHERE task_id = ?`,
		st.mark, id).Scan(&attempt); err != nil {
		return fmt.Errorf("restore publish-blocked task %s: read its latest attempt: %w", id, err)
	}
	_, g, err := s.setTaskStatusTx(ctx, tx, id, TaskVerified, "", "", statusOpts{})
	if err != nil {
		return fmt.Errorf("restore publish-blocked task %s: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET approved_at = COALESCE(approved_at, ?), approved_attempt = ? WHERE id = ?`,
		s.ts(), attempt, id); err != nil {
		return fmt.Errorf("restore the approval of %s: %w", id, err)
	}
	if err := s.appendEventTx(ctx, tx, "task-status", g, id,
		map[string]string{"status": TaskVerified, "phase": "", "reason": ""}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("restore publish-blocked task %s: %w", id, err)
	}
	return nil
}
