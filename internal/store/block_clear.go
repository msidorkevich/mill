package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// The kinds of condition that clear a blocked task (BlockClear.Kind).
const (
	// ClearTaskLands: the task named by Ref lands.
	ClearTaskLands = "task-lands"
	// ClearGoalLands: the goal named by Ref lands.
	ClearGoalLands = "goal-lands"
	// ClearReachable: the host or service named by Ref is reachable again.
	ClearReachable = "reachable"
	// ClearBaseMoved: the base branch named by Ref moves.
	ClearBaseMoved = "base-moved"
	// ClearHostWorks: the host named by Ref works again.
	ClearHostWorks = "host-works"
	// ClearSlept: the machine slept while the task ran; it clears once the machine is awake.
	ClearSlept = "slept"
	// ClearOperator: no condition; only an operator clears the block.
	ClearOperator = "operator"
	// ClearBudget: the task or goal named by Ref gets more budget. An operator acts on it.
	ClearBudget = "budget"
	// ClearCIGreen: CI turns green on the published head; Ref is the head SHA whose CI failed.
	ClearCIGreen = "ci-green"
)

// BlockClear is what clears a blocked task: a condition Kind (one of the Clear* kinds), the
// task, goal, host or branch it refers to (Ref, empty when the kind needs none), and whether a
// retry it clears costs no attempt (Free).
type BlockClear struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref,omitempty"`
	Free bool   `json:"free,omitempty"`
}

// SetBlockClear records c as what clears blocked task id, replacing any earlier record. A
// task that is not blocked is refused with an error naming its status, and nothing changes.
// The record is cleared by every status write that leaves blocked.
func (s *Store) SetBlockClear(ctx context.Context, id string, c BlockClear) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record what clears task %s: %w", id, err)
	}
	defer tx.Rollback()
	var status string
	var repo Repo
	err = tx.QueryRowContext(ctx, `SELECT status, repo_root, repo_remote FROM tasks WHERE id = ?`, id).
		Scan(&status, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("record what clears task %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("record what clears task %s: read its status: %w", id, err)
	}
	if err := s.otherRepo("task", id, repo); err != nil {
		return fmt.Errorf("record what clears task %s: %w", id, err)
	}
	if status != TaskBlocked {
		return fmt.Errorf("record what clears task %s: it is %s, not blocked; nothing was changed, record a clear condition only for a blocked task", id, status)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET clear_kind = ?, clear_ref = ?, clear_free = ? WHERE id = ?`,
		c.Kind, c.Ref, c.Free, id); err != nil {
		return fmt.Errorf("record what clears task %s: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record what clears task %s: %w", id, err)
	}
	return nil
}

// BlockWithClear blocks task id with reason and records c as what clears it, in one
// transaction, and appends a task-status event as SetTaskStatus does. The task's approval and
// its published branch (review ref, published SHA) are kept. A task that cannot become
// blocked is refused and nothing changes.
func (s *Store) BlockWithClear(ctx context.Context, id, reason string, c BlockClear) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("block task %s with a clear condition: %w", id, err)
	}
	defer tx.Rollback()
	_, goalID, err := s.setTaskStatusTx(ctx, tx, id, TaskBlocked, "", reason, statusOpts{})
	if err != nil {
		return fmt.Errorf("block task %s with a clear condition: %w", id, err)
	}
	if err := clearRestackWaitTx(ctx, tx, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET clear_kind = ?, clear_ref = ?, clear_free = ? WHERE id = ?`,
		c.Kind, c.Ref, c.Free, id); err != nil {
		return fmt.Errorf("block task %s with a clear condition: record what clears it: %w", id, err)
	}
	if err := s.appendEventTx(ctx, tx, "task-status", goalID, id,
		map[string]string{"status": TaskBlocked, "phase": "", "reason": reason}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("block task %s with a clear condition: %w", id, err)
	}
	return nil
}

// BlockedUntilCIGreen lists the blocked tasks of the repository at root whose clear
// condition is ClearCIGreen, in id order.
func (s *Store) BlockedUntilCIGreen(ctx context.Context, root string) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks
		WHERE repo_root = ? AND status = ? AND clear_kind = ?
		ORDER BY id`, root, TaskBlocked, ClearCIGreen)
	if err != nil {
		return nil, fmt.Errorf("list the blocked tasks of %s waiting for green CI: %w", root, err)
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		t, err := s.scanTask(rows)
		if err != nil {
			return nil, fmt.Errorf("list the blocked tasks of %s waiting for green CI: %w", root, err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the blocked tasks of %s waiting for green CI: %w", root, err)
	}
	return out, nil
}

// BlockedWithClear lists the blocked tasks of the repository at root that have a recorded
// condition other than ClearOperator and ClearBudget, which an operator acts on, in id order.
func (s *Store) BlockedWithClear(ctx context.Context, root string) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks
		WHERE repo_root = ? AND status = ? AND clear_kind <> '' AND clear_kind NOT IN (?, ?)
		ORDER BY id`, root, TaskBlocked, ClearOperator, ClearBudget)
	if err != nil {
		return nil, fmt.Errorf("list the blocked tasks of %s with a clear condition: %w", root, err)
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		t, err := s.scanTask(rows)
		if err != nil {
			return nil, fmt.Errorf("list the blocked tasks of %s with a clear condition: %w", root, err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the blocked tasks of %s with a clear condition: %w", root, err)
	}
	return out, nil
}
