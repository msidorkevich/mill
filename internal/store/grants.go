package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
)

// Grant is budget the operator granted a task on top of [budget.task].
type Grant struct {
	ID        int64
	TaskID    string
	Limits    budget.Limits
	GrantedBy string
	Origin    string // one of the OpOrigin constants
	CreatedAt time.Time
}

// GrantTaskBudget grants task taskID l on top of its task budget: the budget check adds the
// task's grants to [budget.task] for that task alone; the goal budget stays as configured.
// by says who granted it and origin where the grant came from (cli, dashboard or forge). The
// grant and its operator-action event (action grant, detail the amount) are one transaction.
func (s *Store) GrantTaskBudget(ctx context.Context, taskID string, l budget.Limits, by, origin string) error {
	fail := func(err error) error {
		return fmt.Errorf("grant budget to task %s: %w", taskID, err)
	}
	if err := l.Validate(); err != nil {
		return fail(err)
	}
	if l.IsZero() {
		return fail(errors.New("the grant is empty; grant usd or tokens above 0"))
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback()
	var goal string
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(goal_id, '') FROM tasks WHERE id = ?`, taskID).Scan(&goal)
	if errors.Is(err, sql.ErrNoRows) {
		return fail(fmt.Errorf("%w: no task %s; see mill status for the tasks", ErrNotFound, taskID))
	}
	if err != nil {
		return fail(err)
	}
	// A task without a goal records the event without one; it is checked as for goal "-".
	check := goal
	if check == "" {
		check = "-"
	}
	if err := checkOperatorAction(check, OpGrant, origin); err != nil {
		return fail(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_budget_grants (task_id, usd, tokens, granted_by, origin, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`, taskID, l.USD, l.Tokens, by, origin, s.ts()); err != nil {
		return fail(err)
	}
	if err := s.appendEventTx(ctx, tx, "operator-action", goal, taskID, OperatorActionData{
		Action: OpGrant, Origin: origin, Task: taskID, Detail: grantDetail(l),
	}); err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return nil
}

// grantDetail says how much a grant gives, e.g. "$2.00 and 100000 tokens".
func grantDetail(l budget.Limits) string {
	var parts []string
	if l.USD > 0 {
		parts = append(parts, fmt.Sprintf("$%.2f", l.USD))
	}
	if l.Tokens > 0 {
		parts = append(parts, fmt.Sprintf("%d tokens", l.Tokens))
	}
	return strings.Join(parts, " and ")
}

// TaskBudgetGrants returns the grants of task taskID, oldest first.
func (s *Store) TaskBudgetGrants(ctx context.Context, taskID string) ([]Grant, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, task_id, usd, tokens, granted_by, origin, created_at
		FROM task_budget_grants WHERE task_id = ? ORDER BY id`, taskID)
	if err != nil {
		return nil, fmt.Errorf("read the budget grants of %s: %w", taskID, err)
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var (
			g  Grant
			at string
		)
		if err := rows.Scan(&g.ID, &g.TaskID, &g.Limits.USD, &g.Limits.Tokens, &g.GrantedBy, &g.Origin, &at); err != nil {
			return nil, fmt.Errorf("read the budget grants of %s: %w", taskID, err)
		}
		if g.CreatedAt, err = time.Parse(timeLayout, at); err != nil {
			return nil, fmt.Errorf("read budget grant %d of %s: bad time %q: %w", g.ID, taskID, at, err)
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the budget grants of %s: %w", taskID, err)
	}
	return out, nil
}

// TaskGrantTotal adds up the grants of task taskID through q (the database or a transaction
// on it).
func (s *Store) TaskGrantTotal(ctx context.Context, q rowQueryer, taskID string) (budget.Limits, error) {
	var l budget.Limits
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(SUM(usd), 0), COALESCE(SUM(tokens), 0)
		FROM task_budget_grants WHERE task_id = ?`, taskID).Scan(&l.USD, &l.Tokens); err != nil {
		return budget.Limits{}, fmt.Errorf("add up the budget grants of %s: %w", taskID, err)
	}
	return l, nil
}
