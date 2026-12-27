package store

import (
	"context"
	"errors"
	"fmt"
)

// RecordRunDied appends a run-died event for goalID unless the goal already has one with the
// same run id; the check and the insert share one transaction. It returns whether it wrote.
func (s *Store) RecordRunDied(ctx context.Context, goalID string, d RunDiedData) (bool, error) {
	if d.RunID == "" {
		return false, errors.New("record run-died: the run id is empty; pass the id of the run that died")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("record run-died of %s: %w; check that the mill database is writable and retry", d.RunID, err)
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE kind = 'run-died' AND goal_id = ?
		AND json_extract(data, '$.run_id') = ?`, goalID, d.RunID).Scan(&n); err != nil {
		return false, fmt.Errorf("look for a run-died event of %s: %w; check that the mill database is readable and retry", d.RunID, err)
	}
	if n > 0 {
		return false, nil
	}
	if err := s.appendEventTx(ctx, tx, "run-died", goalID, "", d); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("record run-died of %s: %w; check that the mill database is writable and retry", d.RunID, err)
	}
	return true, nil
}
