package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

const taskGrantUsage = "mill task grant <goal/task>"

// taskBudgetBlockMark is in the block reason of a task its task budget blocks (see the
// pipeline's budget block reason).
const taskBudgetBlockMark = "task budget cannot cover"

// grantView is one budget grant as `mill task show` lists it.
type grantView struct {
	USD       float64   `json:"usd"`
	Tokens    int64     `json:"tokens"`
	GrantedBy string    `json:"granted_by"`
	Origin    string    `json:"origin"`
	At        time.Time `json:"at"`
}

// grantViews returns the grants of task id for `mill task show`, oldest first.
func grantViews(ctx context.Context, s *store.Store, id string) ([]grantView, error) {
	gs, err := s.TaskBudgetGrants(ctx, id)
	if err != nil {
		return nil, err
	}
	var out []grantView
	for _, g := range gs {
		out = append(out, grantView{USD: g.Limits.USD, Tokens: g.Limits.Tokens, GrantedBy: g.GrantedBy, Origin: g.Origin, At: g.CreatedAt})
	}
	return out, nil
}

// runTaskGrant grants a task its task budget blocks one more attempt of its size and retries
// it as `mill task retry` does. A task the goal budget blocks is refused: a grant raises the
// task budget alone.
func runTaskGrant(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "task grant")
	id, code, ok := goalArg(env, "task grant", taskGrantUsage, fs, args)
	if !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill task grant: %v\n", err)
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	claimer := store.NewClaimer("task grant")
	release, err := claimTasksAs(ctx, env, s, claimer, id)
	if err != nil {
		return fail(err)
	}
	defer release()
	t, err := s.GetTask(ctx, id)
	if err != nil {
		return fail(err)
	}
	if t.Status != store.TaskBlocked {
		return fail(fmt.Errorf("task %s is %s, not blocked by its budget: a grant only gives a budget-blocked task one more attempt; nothing was changed", id, t.Status))
	}
	if err := retryable(t); err != nil {
		return fail(err)
	}
	attempts, err := s.Attempts(ctx, id)
	if err != nil {
		return fail(err)
	}
	n := 1
	for _, a := range attempts {
		n = max(n, a.N+1)
	}
	grant := cfg.AttemptBudget(t.Size)
	b := store.BudgetStart{
		TaskID: id, N: n, Role: string(runner.RoleImplementer), Limits: grant, Need: grant,
		Task: cfg.Budget.Task, Goal: cfg.Budget.Goal, Count: cfg.Budget.Count,
	}
	d, err := s.CheckBudget(ctx, b)
	if err != nil {
		return fail(err)
	}
	// The task budget is checked first: check the goal budget alone too, so a task both
	// budgets block is refused rather than granted an attempt the goal budget still blocks.
	goalOnly := b
	goalOnly.Task = budget.Limits{}
	gd, err := s.CheckBudget(ctx, goalOnly)
	if err != nil {
		return fail(err)
	}
	if gd.Verdict == store.BudgetBlock && gd.Goal != "" {
		return fail(fmt.Errorf("goal budget exhausted for %s: spent %s of %s; raise [budget.goal] in .mill/config.toml; a grant does not raise it; nothing was changed",
			gd.Goal, fmtGrantUsage(gd.Spent, cfg.Budget.Count), fmtGrantLimits(cfg.Budget.Goal)))
	}
	if d.Verdict != store.BudgetBlock && !strings.Contains(t.Reason, taskBudgetBlockMark) {
		return fail(fmt.Errorf("task %s is blocked, but not by its budget (%s): retry it with `mill task retry %s` instead; nothing was changed", id, t.Reason, id))
	}
	if grant.IsZero() {
		return fail(fmt.Errorf("the attempt budget of size %s is unlimited, so there is no attempt's worth to grant: set [budget.attempt] in .mill/config.toml, or raise [budget.task]; nothing was changed", t.Size))
	}
	by := env.getenv("USER")
	if by == "" {
		by = "operator"
	}
	if err := s.GrantTaskBudget(ctx, id, grant, by, grantOrigin(env)); err != nil {
		return fail(err)
	}
	line, err := retryClaimed(ctx, env, s, cfg, paths, claimer, t, "task grant")
	if err != nil {
		return fail(fmt.Errorf("granted %s, but the retry failed: %w; run `mill task retry %s`", fmtGrantLimits(grant), err, id))
	}
	if line != "" {
		fmt.Fprintf(env.Stdout, "Granted %s %s (one more %s attempt); %s\n", id, fmtGrantLimits(grant), t.Size, line)
		return ExitOK
	}
	fmt.Fprintf(env.Stdout, "Granted %s %s (one more %s attempt); retrying: back to pending. Next: %s\n", id, fmtGrantLimits(grant), t.Size, retryNext(id))
	return ExitOK
}

// grantOrigin is where a grant came from, read from MILL_ORIGIN: dashboard, else cli.
func grantOrigin(env Env) string {
	if env.getenv(store.OpOriginEnv) == store.OpOriginDashboard {
		return store.OpOriginDashboard
	}
	return store.OpOriginCLI
}

// fmtGrantLimits formats the units l limits, e.g. "$2.00 / 100,000 tok".
func fmtGrantLimits(l budget.Limits) string {
	var parts []string
	if l.USD > 0 {
		parts = append(parts, fmt.Sprintf("$%.2f", l.USD))
	}
	if l.Tokens > 0 {
		parts = append(parts, fmtInt(l.Tokens)+" tok")
	}
	if len(parts) == 0 {
		return "unlimited"
	}
	return strings.Join(parts, " / ")
}

// fmtGrantUsage formats spend as fmtGrantLimits does a budget.
func fmtGrantUsage(u budget.Usage, c budget.Count) string {
	return fmt.Sprintf("$%.2f / %s tok", u.CostUSD, fmtInt(u.Tokens(c)))
}
