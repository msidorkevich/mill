package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// RecordDeadWait appends a dead-wait event for task taskID, which waits on w (shown as text)
// although nothing will end that wait, for the reason why. It appends nothing when the task
// already has a dead-wait event with the same Wait.Key; the check and the insert share one
// transaction. It changes nothing else, and returns whether it wrote.
func (s *Store) RecordDeadWait(ctx context.Context, taskID string, w Wait, text, why string) (bool, error) {
	if !slices.Contains(waitKinds, w.Kind) {
		return false, fmt.Errorf("record dead wait of task %s: unknown wait kind %q; use one of %s", taskID, w.Kind, strings.Join(waitKinds, ", "))
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("record dead wait of task %s: %w; check that the mill database is writable and retry", taskID, err)
	}
	defer tx.Rollback()
	var repo Repo
	err = tx.QueryRowContext(ctx, `SELECT repo_root, repo_remote FROM tasks WHERE id = ?`, taskID).Scan(&repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("record dead wait of task %s: %w", taskID, ErrNotFound)
	}
	if err != nil {
		return false, fmt.Errorf("record dead wait of task %s: %w; check that the mill database is readable and retry", taskID, err)
	}
	if err := s.otherRepo("task", taskID, repo); err != nil {
		return false, err
	}
	key := w.Key()
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE kind = 'dead-wait' AND task_id = ?
		AND json_extract(data, '$.key') = ?`, taskID, key).Scan(&n); err != nil {
		return false, fmt.Errorf("look for a dead-wait event of %s: %w; check that the mill database is readable and retry", taskID, err)
	}
	if n > 0 {
		return false, nil
	}
	goalID, _ := SplitTaskID(taskID)
	if err := s.appendEventTx(ctx, tx, "dead-wait", goalID, taskID,
		DeadWaitData{Wait: w, Key: key, Text: text, Why: why}); err != nil {
		return false, fmt.Errorf("record dead wait of task %s: %w; check that the mill database is writable and retry", taskID, err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("record dead wait of task %s: %w; check that the mill database is writable and retry", taskID, err)
	}
	return true, nil
}
