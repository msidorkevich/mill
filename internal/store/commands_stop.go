package store

import (
	"context"
	"fmt"
	"time"
)

// StopCommand ends the queued or running command id as skipped at at, with reason as its
// outcome, and clears its step. It reports false, changing nothing, when the command has
// already ended. A claim its holder holds on its task is not released: the holder may still
// be at work on the task.
func (s *Store) StopCommand(ctx context.Context, id int64, reason string, at time.Time) (bool, error) {
	// One conditional UPDATE: of a concurrent FinishCommand and StopCommand only one can win.
	res, err := s.db.ExecContext(ctx, `UPDATE commands SET status = ?, outcome = ?, ended_at = ?, step = '', step_since = NULL
		WHERE id = ? AND `+s.commandCond("")+` AND status IN (?, ?)`,
		append([]any{CommandSkipped, reason, at.UTC().Format(timeLayout)}, append(s.withCommandScope(id), CommandQueued, CommandRunning)...)...)
	if err != nil {
		return false, fmt.Errorf("stop command %d: %w; check that the mill database is writable and retry", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("stop command %d: %w; check that the mill database is readable and retry", id, err)
	}
	return n > 0, nil
}
