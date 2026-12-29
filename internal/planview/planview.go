// Package planview builds the view of a draft goal's planned tasks: each task of the stored
// plan with the model it would run on and an estimate of its cost.
package planview

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/price"
	"github.com/msidorkevich/mill/internal/store"
)

// Task is one planned task with its model and cost estimate.
type Task struct {
	ID, Title, Kind, Size, Complexity string
	// ComplexityReason is the planner's reason for the complexity.
	ComplexityReason string
	// Model is the model the task's first attempt runs on; "" when the config maps none.
	Model, ModelWhy string
	DependsOn       []string
	Owns            []string
	Checks          []string
	Acceptance      []string
	Spec            string
	// CostLowUSD and CostHighUSD estimate the task's cost; nil when a model has no rates.
	CostLowUSD, CostHighUSD *float64
	// CostBasis is "stats" when the estimate comes from the costs of CostTasks past tasks of
	// the same size, complexity and model, "budget" when it comes from budget limits.
	CostBasis string
	CostTasks int
	// CostAvgUSD is the mean past-task cost behind a "stats" estimate.
	CostAvgUSD float64
}

// Planned returns the tasks of the draft goal g's stored plan in plan (dependency) order.
func Planned(ctx context.Context, cfg config.Config, s *store.Store, g store.Goal) ([]Task, error) {
	p, err := plan.Parse(g.Plan)
	if err != nil {
		return nil, fmt.Errorf("stored plan of %s is unreadable: %w; fix it with `mill plan edit %s`", g.ID, err, g.ID)
	}
	return FromPlan(ctx, cfg, s, g.ID, p)
}

// FromPlan returns the tasks of p, which belongs to goal id, in dependency order.
func FromPlan(ctx context.Context, cfg config.Config, s *store.Store, id string, p plan.Plan) ([]Task, error) {
	order, err := p.Order()
	if err != nil {
		return nil, fmt.Errorf("plan of %s has no valid order: %w; fix it with `mill plan edit %s`", id, err, id)
	}
	byID := map[string]int{}
	for i, t := range p.Tasks {
		byID[t.ID] = i
	}
	var tasks []Task
	for _, tid := range order {
		t := p.Tasks[byID[tid]]
		pt := Task{ID: t.ID, Title: t.Title, Kind: t.Kind, Size: t.Size, Complexity: t.Complexity,
			ComplexityReason: t.ComplexityReason, DependsOn: t.DependsOn, Owns: t.Owns,
			Checks: t.Checks, Acceptance: t.Acceptance, Spec: t.Spec}
		pt.Model, pt.ModelWhy = cfg.TaskModel(t.Size, t.Complexity, t.Model)
		if err := pt.Estimate(ctx, cfg, s); err != nil {
			return nil, err
		}
		tasks = append(tasks, pt)
	}
	return tasks, nil
}

// Estimate fills the cost fields from the task's size, complexity and model.
func (t *Task) Estimate(ctx context.Context, cfg config.Config, s *store.Store) error {
	var past []float64
	if t.Model != "" {
		var err error
		if past, err = s.GroupTaskCosts(ctx, t.Size, t.Complexity, t.Model); err != nil {
			return err
		}
	}
	if len(past) >= minStatsTasks {
		lo, hi := percentile(past, 0.25), percentile(past, 0.90)
		t.CostLowUSD, t.CostHighUSD = &lo, &hi
		t.CostBasis, t.CostTasks = "stats", len(past)
		t.CostAvgUSD = 0
		for _, c := range past {
			t.CostAvgUSD += c
		}
		t.CostAvgUSD /= float64(len(past))
		return nil
	}
	t.CostBasis = "budget"
	if lo, hi, ok := taskCostRange(cfg, t.Model, t.Size); ok {
		t.CostLowUSD, t.CostHighUSD = &lo, &hi
	}
	return nil
}

// minStatsTasks is how many finished past tasks of a task's size, complexity and model plan
// show needs before it estimates the task's cost from their costs instead of budget limits.
const minStatsTasks = 3

// percentile returns the p-th (0..1) percentile of the ascending values, interpolating
// linearly between the closest ranks.
func percentile(sorted []float64, p float64) float64 {
	pos := p * float64(len(sorted)-1)
	i := int(pos)
	if i+1 >= len(sorted) {
		return sorted[len(sorted)-1]
	}
	return sorted[i] + (pos-float64(i))*(sorted[i+1]-sorted[i])
}

// taskCostRange estimates a task's cost on model. Low is one attempt using half its token
// limit, with a verifier doing the same; high is every attempt (escalating) using its whole
// limit with its verifier, capped at budget.task.usd when set. ok is false when any model
// involved has no rates.
func taskCostRange(cfg config.Config, model, size string) (lo, hi float64, ok bool) {
	limit := cfg.AttemptBudget(size).Tokens
	pair := func(m string, tokens int64) (float64, bool) {
		a, ok1 := price.TokenCost(m, tokens, cfg.Prices)
		b, ok2 := price.TokenCost(cfg.VerifierModel(m), tokens, cfg.Prices)
		return a + b, ok1 && ok2
	}
	lo, ok = pair(model, limit/2)
	if !ok {
		return 0, 0, false
	}
	for i := 0; i < cfg.MaxAttempts; i++ {
		c, ok := pair(cfg.Escalate(model, i), limit)
		if !ok {
			return 0, 0, false
		}
		hi += c
	}
	if cap := cfg.Budget.Task.USD; cap > 0 {
		hi = min(hi, cap)
		lo = min(lo, hi)
	}
	return lo, hi, true
}
