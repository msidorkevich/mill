package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// SetReadyWait records what the green published task id waits on (Task.WaitReason) while its
// status is published, ci-green or ci-red; an empty reason clears it. Like SetWaitReason it
// clears a typed wait (see SetWait) too, writes only when the value differs, appends no event
// and leaves updated_at alone. A task in another status is left as it is, without an error.
func (s *Store) SetReadyWait(ctx context.Context, id, reason string) error {
	var status, cur, wait string
	var repo Repo
	err := s.db.QueryRowContext(ctx, `SELECT status, wait_reason, wait, repo_root, repo_remote FROM tasks WHERE id = ?`, id).
		Scan(&status, &cur, &wait, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("set ready wait of task %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("set ready wait of task %s: %w; check that the mill database is readable and retry", id, err)
	}
	if err := s.otherRepo("task", id, repo); err != nil {
		return err
	}
	switch status {
	case TaskPublished, TaskCIGreen, TaskCIRed:
	default:
		return nil
	}
	if cur == reason && wait == "" {
		return nil
	}
	// The status is checked again: the task may have landed or moved on since it was read.
	if _, err := s.db.ExecContext(ctx, `UPDATE tasks SET wait_reason = ?, wait = '' WHERE id = ? AND status IN (?, ?, ?) AND (wait_reason <> ? OR wait <> '')`,
		reason, id, TaskPublished, TaskCIGreen, TaskCIRed, reason); err != nil {
		return fmt.Errorf("set ready wait of task %s: %w; check that the mill database is writable and retry", id, err)
	}
	return nil
}
