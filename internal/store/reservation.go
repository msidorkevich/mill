package store

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/budget"
)

// BudgetStart is an attempt to start within the budgets of its task and goal.
type BudgetStart struct {
	TaskID string
	N      int
	Role   string
	Origin string // one of the Origin constants
	// Limits are the limits the agent runs with: what the attempt reserves while it runs.
	Limits budget.Limits
	// Need is what both budgets must still cover for the attempt to start.
	Need budget.Limits
	// Task and Goal are the budgets; Goal counts only for a task of a goal.
	Task, Goal budget.Limits
	Count      budget.Count
}

// BudgetVerdict is what the budgets say about an attempt to start.
type BudgetVerdict string

const (
	BudgetFits  BudgetVerdict = "fits"
	BudgetWait  BudgetVerdict = "wait"  // it does not fit while other attempts under the budget run
	BudgetBlock BudgetVerdict = "block" // it does not fit, and no other attempt under the budget runs
)

// BudgetDecision is the outcome of a budget check.
type BudgetDecision struct {
	Verdict BudgetVerdict
	// AttemptID is the attempt StartAttemptInBudget started, when Verdict is BudgetFits.
	AttemptID int64
	// The rest describes the budget that does not cover the attempt. Goal is the goal whose
	// budget it is, "" for the task budget; Reserved is what the other running attempts may
	// use beyond Spent.
	Goal     string
	Spent    budget.Usage
	Reserved budget.Limits
}

// StartAttemptInBudget starts the attempt (see StartAttemptOrigin) when the budgets of its
// task and goal cover what it needs on top of what is spent and what the other running
// attempts reserve: the limits each was started with, less what it used so far. The check and
// the start are one write transaction, so of attempts that start at once, also in several
// processes, only as many start as the budgets cover. Attempts of a task whose claim is held
// by a dead process reserve nothing and do not count as running; those of an unclaimed task do.
func (s *Store) StartAttemptInBudget(ctx context.Context, b BudgetStart) (BudgetDecision, error) {
	// Liveness (ps) is judged before the write transaction, never while holding its lock.
	_, dead, err := s.liveClaimSplit(ctx)
	if err != nil {
		return BudgetDecision{}, fmt.Errorf("check the budget of %s: %w", b.TaskID, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return BudgetDecision{}, fmt.Errorf("check the budget of %s: %w", b.TaskID, err)
	}
	defer tx.Rollback()
	d, err := s.decideBudget(ctx, tx, b, dead)
	if err != nil || d.Verdict != BudgetFits {
		return d, err
	}
	if d.AttemptID, err = s.startAttemptTx(ctx, tx, b.TaskID, b.N, b.Role, b.Origin); err != nil {
		return BudgetDecision{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE attempts SET reserve_usd = ?, reserve_tokens = ? WHERE id = ?`,
		b.Limits.USD, b.Limits.Tokens, d.AttemptID); err != nil {
		return BudgetDecision{}, fmt.Errorf("reserve the limits of attempt %s #%d %s: %w", b.TaskID, b.N, b.Role, err)
	}
	if err := tx.Commit(); err != nil {
		return BudgetDecision{}, fmt.Errorf("start attempt %s #%d %s: %w", b.TaskID, b.N, b.Role, err)
	}
	return d, nil
}

// CheckBudget is the check of StartAttemptInBudget alone, for a task that waits: it starts
// nothing and takes no write lock.
func (s *Store) CheckBudget(ctx context.Context, b BudgetStart) (BudgetDecision, error) {
	_, dead, err := s.liveClaimSplit(ctx)
	if err != nil {
		return BudgetDecision{}, fmt.Errorf("check the budget of %s: %w", b.TaskID, err)
	}
	return s.decideBudget(ctx, s.db, b, dead)
}

// budgetQueryer is the database or a transaction on it.
type budgetQueryer interface {
	queryer
	rowQueryer
}

// budgetSum is what the attempts under one budget add up to.
type budgetSum struct {
	spent     budget.Usage
	committed budget.Usage // spent plus reserved; its tokens, as counted, are input tokens
	running   bool         // an attempt other than the one to start runs
}

// decideBudget checks b against the budgets of its task and goal; dead are the claims judged
// dead by liveClaimSplit. The task budget is b.Task plus the task's grants (see
// GrantTaskBudget), read through q so the check sees the grants of its own transaction; the
// goal budget is b.Goal alone.
func (s *Store) decideBudget(ctx context.Context, q budgetQueryer, b BudgetStart, dead []TaskClaim) (BudgetDecision, error) {
	fail := func(err error) (BudgetDecision, error) {
		return BudgetDecision{}, fmt.Errorf("check the budget of %s: %w", b.TaskID, err)
	}
	var goal string
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(goal_id, '') FROM tasks WHERE id = ?`, b.TaskID).Scan(&goal); err != nil {
		return fail(err)
	}
	// The task's grants raise its task budget, in the units that have a limit (0 = none).
	grant, err := s.TaskGrantTotal(ctx, q, b.TaskID)
	if err != nil {
		return fail(err)
	}
	taskLimit := b.Task
	if taskLimit.USD > 0 {
		taskLimit.USD += grant.USD
	}
	if taskLimit.Tokens > 0 {
		taskLimit.Tokens += grant.Tokens
	}
	// A dead claim that was replaced since it was judged is live.
	deadOwner := map[string]string{}
	if len(dead) > 0 {
		for _, c := range dead {
			deadOwner[c.TaskID] = c.Owner
		}
		claims, err := s.allClaims(ctx, q)
		if err != nil {
			return fail(fmt.Errorf("list task claims: %w", err))
		}
		for _, c := range claims {
			if deadOwner[c.TaskID] != c.Owner {
				delete(deadOwner, c.TaskID)
			}
		}
	}
	rows, err := q.QueryContext(ctx, `SELECT a.task_id, a.n, a.role, a.status, a.input_tokens, a.output_tokens,
		a.cache_write_tokens, a.cache_read_tokens, a.cost_usd, a.prior_input_tokens, a.prior_output_tokens,
		a.prior_cache_write_tokens, a.prior_cache_read_tokens, a.prior_cost_usd, a.reserve_usd, a.reserve_tokens
		FROM attempts a JOIN tasks t ON t.id = a.task_id
		WHERE a.task_id = ? OR (? <> '' AND t.goal_id = ?)`, b.TaskID, goal, goal)
	if err != nil {
		return fail(err)
	}
	defer rows.Close()
	var task, all budgetSum
	for rows.Next() {
		var (
			id, role, status string
			n                int
			u, prior         budget.Usage
			limits           budget.Limits
		)
		if err := rows.Scan(&id, &n, &role, &status, &u.InputTokens, &u.OutputTokens, &u.CacheWriteTokens, &u.CacheReadTokens,
			&u.CostUSD, &prior.InputTokens, &prior.OutputTokens, &prior.CacheWriteTokens, &prior.CacheReadTokens,
			&prior.CostUSD, &limits.USD, &limits.Tokens); err != nil {
			return fail(err)
		}
		// The row the attempt itself would reuse is no other attempt.
		running := status == AttemptRunning && !(id == b.TaskID && n == b.N && role == b.Role)
		if _, gone := deadOwner[id]; gone {
			running = false
		}
		if !running {
			limits = budget.Limits{}
		}
		// The limits are those of the row's current run; earlier runs (prior) used none of them.
		if limits.USD > 0 {
			limits.USD += prior.CostUSD
		}
		if limits.Tokens > 0 {
			limits.Tokens += prior.Tokens(b.Count)
		}
		sums := []*budgetSum{&all}
		if id == b.TaskID {
			sums = append(sums, &task)
		}
		for _, sum := range sums {
			sum.spent = sum.spent.Add(u)
			sum.committed = sum.committed.Add(budget.Committed(limits, u, b.Count))
			sum.running = sum.running || running
		}
	}
	if err := rows.Err(); err != nil {
		return fail(err)
	}
	if d := task.decide(taskLimit, b); d.Verdict != BudgetFits || goal == "" {
		return d, nil
	}
	d := all.decide(b.Goal, b)
	d.Goal = goal
	return d, nil
}

// decide checks what b needs against limit.
func (sum budgetSum) decide(limit budget.Limits, b BudgetStart) BudgetDecision {
	d := BudgetDecision{Verdict: BudgetFits, Spent: sum.spent, Reserved: budget.Limits{
		USD:    sum.committed.CostUSD - sum.spent.CostUSD,
		Tokens: sum.committed.InputTokens - sum.spent.Tokens(b.Count),
	}}
	switch {
	case budget.Covers(limit, sum.committed, b.Need, b.Count):
	case sum.running:
		d.Verdict = BudgetWait
	default:
		d.Verdict = BudgetBlock
	}
	return d
}
