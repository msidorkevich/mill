package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// LastBlockedPhase returns the phase of the task's most recent block (its blocked_phase). It
// is empty when the task was never blocked, or when it later reached verified, published,
// landed or dropped. A later reset to pending keeps it, since that is what --retry-blocked
// does. reason is always empty: no caller uses it, and the block's reason is not kept apart
// from the task's current reason.
func (s *Store) LastBlockedPhase(ctx context.Context, taskID string) (phase, reason string, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT blocked_phase FROM tasks WHERE id = ?`, taskID).Scan(&phase)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	if err != nil {
		return "", "", fmt.Errorf("task %s: read the phase of its last block: %w", taskID, err)
	}
	return phase, "", nil
}
