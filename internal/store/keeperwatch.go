package store

import (
	"context"
	"fmt"
)

// DeleteKeeperWatch removes the record of watch id: a watch that ended without watching anything
// (a `mill run` that did no watch phase) leaves no record behind. A watch already removed (by
// another watch of its goal starting) is not an error.
func (s *Store) DeleteKeeperWatch(ctx context.Context, id int64) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM keeper_watches WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete keeper watch %d: %w; check that the mill database is writable and retry", id, err)
	}
	return nil
}
