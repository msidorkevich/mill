package store

import (
	"context"
	"fmt"
)

// LatestFinishedCommand returns the command of kind on task taskID that was queued last among
// the commands that ended done, failed or skipped; ok is false when none did. It changes
// nothing.
func (s *Store) LatestFinishedCommand(ctx context.Context, kind, taskID string) (w Command, ok bool, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+keeperWorkCols+` FROM commands
		WHERE kind = ? AND task_id = ? AND status IN (?, ?, ?) AND `+s.commandCond("")+` ORDER BY id DESC LIMIT 1`,
		s.withCommandScope(kind, taskID, CommandDone, CommandFailed, CommandSkipped)...)
	if err != nil {
		return Command{}, false, fmt.Errorf("read the last ended %s command of %s: %w; check that the mill database is readable and retry", kind, taskID, err)
	}
	defer rows.Close()
	if rows.Next() {
		if w, err = scanCommand(rows); err != nil {
			return Command{}, false, fmt.Errorf("read the last ended %s command of %s: %w", kind, taskID, err)
		}
		ok = true
	}
	if err := rows.Err(); err != nil {
		return Command{}, false, fmt.Errorf("read the last ended %s command of %s: %w; check that the mill database is readable and retry", kind, taskID, err)
	}
	return w, ok, nil
}
