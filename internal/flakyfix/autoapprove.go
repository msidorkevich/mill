package flakyfix

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/price"
	"github.com/msidorkevich/mill/internal/store"
)

// budgetSize is the task size whose budget a flaky-fix goal must fit to be approved by mill.
const budgetSize = "S"

// minStatsTasks is how many finished past tasks of a task's size, complexity and model the
// estimate needs before it uses their costs instead of budget limits (as `mill plan show`).
const minStatsTasks = 3

// PlanSHA256 is the hash a flaky-fix-drafted event records: of the stored plan JSON.
func PlanSHA256(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// drafted records that mill drafted goalID to fix the flaky tests of forTask, with the hash of
// its stored plan.
func drafted(ctx context.Context, s *store.Store, goalID, forTask string) error {
	g, err := s.GetGoal(ctx, goalID)
	if err != nil {
		return fmt.Errorf("read the flaky-fix goal %s to record its plan: %w", goalID, err)
	}
	if _, err := s.AppendEvent(ctx, "flaky-fix-drafted", goalID, "",
		store.FlakyFixDraftedData{PlanSHA256: PlanSHA256(g.Plan), ForTask: forTask}); err != nil {
		return fmt.Errorf("record that goal %s was drafted to fix the flaky tests of %s: %w", goalID, seenIn(forTask), err)
	}
	return nil
}

// AutoApprove approves the flaky-fix draft goalID, drafted for forTask ("" for the base
// branch), when
// cfg.AutoApproveFlakyFix is set, the goal is a draft that fixes flaky tests, its plan is the
// one mill drafted (flaky-fix-drafted), every task is size S and the plan's estimated maximum
// cost is within what one S task can cost. Otherwise it leaves the draft and why says what
// failed. A condition it cannot decide counts as failed.
func AutoApprove(ctx context.Context, s *store.Store, cfg config.Config, goalID, forTask string) (approved bool, why string, err error) {
	if !cfg.AutoApproveFlakyFix {
		return false, "auto_approve_flaky_fix is off", nil
	}
	g, err := s.GetGoal(ctx, goalID)
	if err != nil {
		return false, "", fmt.Errorf("read the flaky-fix goal %s: %w", goalID, err)
	}
	if g.Status != store.GoalDraft {
		return false, fmt.Sprintf("goal %s is %s, not a draft", goalID, g.Status), nil
	}
	fixes, err := s.FlakyFixes(ctx, goalID)
	if err != nil {
		return false, "", fmt.Errorf("read what goal %s fixes: %w", goalID, err)
	}
	if len(fixes) == 0 {
		return false, fmt.Sprintf("goal %s fixes no flaky test", goalID), nil
	}
	if !slices.ContainsFunc(fixes, func(n store.FlakyName) bool { return n.Kind == store.FlakyTest }) {
		return false, "no failing test named: a flaky-fix goal needs a test to fix", nil
	}
	want, err := draftedHash(ctx, s, goalID)
	if err != nil {
		return false, "", err
	}
	if want == "" {
		return false, fmt.Sprintf("goal %s has no flaky-fix-drafted event: mill did not draft its plan", goalID), nil
	}
	if PlanSHA256(g.Plan) != want {
		return false, fmt.Sprintf("the plan of %s was edited after mill drafted it", goalID), nil
	}
	p, err := plan.Parse(g.Plan)
	if err != nil {
		return false, fmt.Sprintf("the stored plan of %s is unreadable: %v", goalID, err), nil
	}
	if err := p.Validate(plan.Options{}); err != nil {
		return false, fmt.Sprintf("the stored plan of %s is not valid: %v", goalID, err), nil
	}
	for _, t := range p.Tasks {
		if t.Size != budgetSize {
			return false, fmt.Sprintf("task %s is size %s, not %s", t.ID, t.Size, budgetSize), nil
		}
	}
	if cfg.AttemptBudget(budgetSize).Tokens <= 0 {
		return false, fmt.Sprintf("the %s budget sets no token limit, so the plan's maximum cost cannot be estimated", budgetSize), nil
	}
	est, ok, why, err := planMaxCost(ctx, s, cfg, p)
	if err != nil || !ok {
		return false, why, err
	}
	_, limit, ok := taskCostRange(cfg, cfg.Model(budgetSize), budgetSize)
	if !ok {
		return false, fmt.Sprintf("the %s budget cannot be priced: model %q has no prices; add [prices] to the config", budgetSize, cfg.Model(budgetSize)), nil
	}
	if est > limit {
		return false, fmt.Sprintf("the plan's estimated maximum cost $%.2f exceeds the %s budget $%.2f", est, budgetSize, limit), nil
	}
	if err := s.ApproveGoal(ctx, goalID, p); err != nil {
		return false, "", fmt.Errorf("approve the flaky-fix goal %s: %w", goalID, err)
	}
	if _, err := s.AppendEvent(ctx, "flaky-fix-auto-approved", goalID, "", store.FlakyFixAutoApprovedData{ForTask: forTask}); err != nil {
		return true, "", fmt.Errorf("goal %s is approved, but recording that mill approved it failed: %w", goalID, err)
	}
	return true, "", nil
}

// draftedHash returns the plan hash of goalID's last flaky-fix-drafted event; "" when it has
// none.
func draftedHash(ctx context.Context, s *store.Store, goalID string) (string, error) {
	evs, err := s.QueryEvents(ctx, store.EventQuery{GoalID: goalID})
	if err != nil {
		return "", fmt.Errorf("read the events of goal %s: %w", goalID, err)
	}
	hash := ""
	for _, e := range evs {
		if e.Kind != "flaky-fix-drafted" || e.GoalID != goalID {
			continue
		}
		var d store.FlakyFixDraftedData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return "", fmt.Errorf("goal %s: corrupt flaky-fix-drafted event %d: %w; check the mill database", goalID, e.Seq, err)
		}
		hash = d.PlanSHA256
	}
	return hash, nil
}

// planMaxCost sums the upper cost estimates of p's tasks the way `mill plan show` does: the
// 90th percentile of past tasks of the same size, complexity and model when there are enough,
// else the budget limits. ok is false, and why says which task, when a task cannot be priced.
func planMaxCost(ctx context.Context, s *store.Store, cfg config.Config, p plan.Plan) (total float64, ok bool, why string, err error) {
	for _, t := range p.Tasks {
		model, mwhy := cfg.TaskModel(t.Size, t.Complexity, t.Model)
		if model == "" {
			return 0, false, fmt.Sprintf("the cost of task %s cannot be estimated: %s", t.ID, mwhy), nil
		}
		past, err := s.GroupTaskCosts(ctx, t.Size, t.Complexity, model)
		if err != nil {
			return 0, false, "", fmt.Errorf("read past costs to estimate task %s: %w", t.ID, err)
		}
		if len(past) >= minStatsTasks {
			slices.Sort(past)
			total += percentile(past, 0.90)
			continue
		}
		_, hi, ok := taskCostRange(cfg, model, t.Size)
		if !ok {
			return 0, false, fmt.Sprintf("the cost of task %s cannot be estimated: model %s has no prices; add [prices] to the config", t.ID, model), nil
		}
		total += hi
	}
	return total, true, "", nil
}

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

// taskCostRange estimates a task's cost on model from the budget limits, as `mill plan show`
// does: low is one attempt using half its token limit with a verifier doing the same; high is
// every attempt (escalating) using its whole limit with its verifier, capped at
// budget.task.usd when set. ok is false when any model involved has no rates.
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
