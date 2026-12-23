package store

import (
	"context"
	"fmt"
)

// AddTaskScopeFiles records files as extra scope files of task taskID, added by source. A
// file already recorded for the task keeps its row and its first source, so calling it again
// changes nothing.
func (s *Store) AddTaskScopeFiles(ctx context.Context, taskID, source string, files []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record scope files of task %s: %w", taskID, err)
	}
	defer tx.Rollback()
	at := watchTime(s.now())
	for _, f := range files {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO task_scope_files (task_id, file, source, created_at) VALUES (?, ?, ?, ?)`,
			taskID, f, source, at); err != nil {
			return fmt.Errorf("record scope file %q of task %s: %w", f, taskID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record scope files of task %s: %w", taskID, err)
	}
	return nil
}

// TaskScopeFiles returns the extra scope files of task taskID, sorted.
func (s *Store) TaskScopeFiles(ctx context.Context, taskID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT file FROM task_scope_files WHERE task_id = ? ORDER BY file`, taskID)
	if err != nil {
		return nil, fmt.Errorf("read scope files of task %s: %w", taskID, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, fmt.Errorf("read scope files of task %s: %w", taskID, err)
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read scope files of task %s: %w", taskID, err)
	}
	return out, nil
}
