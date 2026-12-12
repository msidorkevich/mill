package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// GoalGraph returns the task graph of an approved (non-draft) goal, built only from the task
// and deps rows: the goal's tasks in rowid order, dropped tasks included, each with every
// spec field read from the spec columns and DependsOn holding the local ids of its deps rows
// in rowid order. Goal and Assumptions are empty. The goal's stored plan is not read.
func (s *Store) GoalGraph(ctx context.Context, goalID string) (plan.Plan, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return plan.Plan{}, fmt.Errorf("read the task graph of goal %s: %w", goalID, err)
	}
	defer tx.Rollback()
	var status string
	err = tx.QueryRowContext(ctx, `SELECT status FROM goals WHERE id = ?`, goalID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return plan.Plan{}, fmt.Errorf("goal %s: %w", goalID, ErrNotFound)
	}
	if err != nil {
		return plan.Plan{}, fmt.Errorf("read the task graph of goal %s: %w", goalID, err)
	}
	if status == GoalDraft {
		return plan.Plan{}, fmt.Errorf("goal %s is a draft: a draft has no task rows, read its plan with `mill plan show %s`", goalID, goalID)
	}
	return goalGraphTx(ctx, tx, goalID)
}

// goalGraphTx builds the task graph of goalID from its task and deps rows within tx, as
// GoalGraph describes. It does not check the goal's status.
func goalGraphTx(ctx context.Context, tx *sql.Tx, goalID string) (plan.Plan, error) {
	p := plan.Plan{Tasks: []taskspec.Spec{}}
	rows, err := tx.QueryContext(ctx, `SELECT id, title, kind, spec, acceptance, checks, owns, size,
		complexity, complexity_reason, model FROM tasks WHERE goal_id = ? ORDER BY rowid`, goalID)
	if err != nil {
		return plan.Plan{}, fmt.Errorf("read the tasks of goal %s: %w", goalID, err)
	}
	idx := map[string]int{} // full id -> position in p.Tasks
	for rows.Next() {
		var t taskspec.Spec
		var full, acc, chk, own string
		if err := rows.Scan(&full, &t.Title, &t.Kind, &t.Spec, &acc, &chk, &own, &t.Size,
			&t.Complexity, &t.ComplexityReason, &t.Model); err != nil {
			rows.Close()
			return plan.Plan{}, fmt.Errorf("read the tasks of goal %s: %w", goalID, err)
		}
		for _, f := range []struct {
			raw string
			dst *[]string
		}{{acc, &t.Acceptance}, {chk, &t.Checks}, {own, &t.Owns}} {
			if err := json.Unmarshal([]byte(f.raw), f.dst); err != nil {
				rows.Close()
				return plan.Plan{}, fmt.Errorf("task %s: corrupt list: %w", full, err)
			}
		}
		_, t.ID = SplitTaskID(full)
		t.ApplyDefaults()
		idx[full] = len(p.Tasks)
		p.Tasks = append(p.Tasks, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return plan.Plan{}, fmt.Errorf("read the tasks of goal %s: %w", goalID, err)
	}
	rows.Close()

	rows, err = tx.QueryContext(ctx, `SELECT d.task_id, d.depends_on FROM deps d
		JOIN tasks t ON t.id = d.task_id WHERE t.goal_id = ? ORDER BY d.rowid`, goalID)
	if err != nil {
		return plan.Plan{}, fmt.Errorf("read the dependencies of goal %s: %w", goalID, err)
	}
	defer rows.Close()
	for rows.Next() {
		var from, to string
		if err := rows.Scan(&from, &to); err != nil {
			return plan.Plan{}, fmt.Errorf("read the dependencies of goal %s: %w", goalID, err)
		}
		i, ok := idx[from]
		if !ok {
			continue
		}
		_, local := SplitTaskID(to)
		p.Tasks[i].DependsOn = append(p.Tasks[i].DependsOn, local)
	}
	if err := rows.Err(); err != nil {
		return plan.Plan{}, fmt.Errorf("read the dependencies of goal %s: %w", goalID, err)
	}
	return p, nil
}
