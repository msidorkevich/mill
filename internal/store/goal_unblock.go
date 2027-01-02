package store

import (
	"context"
	"database/sql"
	"fmt"
)

// unblockGoalTx recomputes goal g inside tx after one of its tasks left blocked. A blocked goal
// with no blocked task left becomes done when every task is verified, published, ci_green,
// ci_red, mergeable, landed or dropped, else approved, with an empty reason and a goal-status event. A goal
// that is not blocked, or that still has a blocked task, is left alone.
func (s *Store) unblockGoalTx(ctx context.Context, tx *sql.Tx, g string) error {
	if g == "" {
		return nil
	}
	var gstatus string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM goals WHERE id = ?`, g).Scan(&gstatus); err != nil {
		return fmt.Errorf("read goal %s: %w", g, err)
	}
	if gstatus != GoalBlocked {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT status FROM tasks WHERE goal_id = ?`, g)
	if err != nil {
		return fmt.Errorf("read the tasks of goal %s: %w", g, err)
	}
	defer rows.Close()
	allDone := true
	for rows.Next() {
		var st string
		if err := rows.Scan(&st); err != nil {
			return fmt.Errorf("read the tasks of goal %s: %w", g, err)
		}
		switch st {
		case TaskBlocked:
			return nil
		case TaskVerified, TaskPublished, TaskCIGreen, TaskCIRed, TaskMergeable, TaskLanded, TaskDropped:
		default:
			allDone = false
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the tasks of goal %s: %w", g, err)
	}
	rows.Close()
	to := GoalApproved
	if allDone {
		to = GoalDone
	}
	if err := s.setGoalStatusTx(ctx, tx, g, to, ""); err != nil {
		return fmt.Errorf("set goal %s %s: %w", g, to, err)
	}
	return nil
}
