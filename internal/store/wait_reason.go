package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// SetWaitReason records why the ready pending task id does not start yet (Task.WaitReason);
// an empty reason clears it. It clears a typed wait (see SetWait) too. It writes only when the
// value differs and only while the task is pending: a task in another status is left as it is,
// without an error. It appends no event and leaves updated_at alone, as the task itself does
// not change.
func (s *Store) SetWaitReason(ctx context.Context, id, reason string) error {
	var status, cur, wait string
	var repo Repo
	err := s.db.QueryRowContext(ctx, `SELECT status, wait_reason, wait, repo_root, repo_remote FROM tasks WHERE id = ?`, id).
		Scan(&status, &cur, &wait, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("set wait reason of task %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("set wait reason of task %s: %w", id, err)
	}
	if err := s.otherRepo("task", id, repo); err != nil {
		return err
	}
	if status != TaskPending || (cur == reason && wait == "") {
		return nil
	}
	// The status is checked again: the task may have started since it was read.
	if _, err := s.db.ExecContext(ctx, `UPDATE tasks SET wait_reason = ?, wait = '' WHERE id = ? AND status = ? AND (wait_reason <> ? OR wait <> '')`,
		reason, id, TaskPending, reason); err != nil {
		return fmt.Errorf("set wait reason of task %s: %w", id, err)
	}
	return nil
}

// clearWaitReasonsTx clears the wait and the wait reason of every task of the store's
// repository: the run that recorded them is gone.
func (s *Store) clearWaitReasonsTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET wait_reason = '', wait = '' WHERE (wait_reason <> '' OR wait <> '') AND `+s.repoCond("repo_root"),
		s.repoArgs()...); err != nil {
		return fmt.Errorf("clear the wait reasons: %w", err)
	}
	return nil
}
