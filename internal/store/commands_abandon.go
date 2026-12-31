package store

import (
	"context"
	"fmt"
	"time"
)

// AbandonCommand ends the queued command id as skipped at at, with reason as its outcome: its
// requester no longer wants it. It reports false, changing nothing, when the command is no
// longer queued (an executor took it up or it ended): a running command is left to finish.
func (s *Store) AbandonCommand(ctx context.Context, id int64, reason string, at time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE commands SET status = ?, outcome = ?, ended_at = ? WHERE id = ? AND `+s.commandCond("")+` AND status = ?`,
		append([]any{CommandSkipped, reason, at.UTC().Format(timeLayout)}, append(s.withCommandScope(id), CommandQueued)...)...)
	if err != nil {
		return false, fmt.Errorf("abandon command %d: %w; check that the mill database is writable and retry", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("abandon command %d: %w; check that the mill database is readable and retry", id, err)
	}
	return n > 0, nil
}
