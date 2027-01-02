package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// DefaultBudgetPoll is how often a task waiting for budget checks again when
// Pipeline.BudgetPoll is zero.
const DefaultBudgetPoll = 2 * time.Second

func (p *Pipeline) budgetPoll() time.Duration {
	if p.BudgetPoll > 0 {
		return p.BudgetPoll
	}
	return DefaultBudgetPoll
}

// reserve returns what the budgets must still cover before an agent of role runs for a task
// of the given size, and how a block reason says that they cannot. A verifier may use its
// share of an attempt, any other agent a whole one.
func (p *Pipeline) reserve(role runner.Role, size string) (need budget.Limits, what, user string) {
	if role == runner.RoleVerifier {
		return p.Cfg.VerifierBudget(size), "the verifier", "the verifier"
	}
	return p.Cfg.AttemptBudget(size), "another attempt", "an attempt"
}

// agentStart is how startAttempt ended, or how runAttempt started the agent.
type agentStart struct {
	id     int64  // the running attempt; 0 when the agent must not run
	stop   string // why the agent must not run: the budget, "interrupted" or an expired login
	budget string // the task or goal whose budget does not cover the agent, when that is the stop
	paused bool   // the run starts no more agents (ErrAgentsPaused)
	waited bool   // the task waited for budget that running attempts reserved
	reason string // the wait reason last shown
}

// startAttempt inserts the running attempt of the next agent of t, which runs role under
// limits, when the task and goal budgets cover it and what the other running attempts may
// still use (BG2). When only those attempts keep it from fitting, the task gives up its agent
// slot and waits in PhaseBudgetWait until it fits or none of them runs. With restore the task
// gets the phase and reason of t back after the wait; otherwise the caller sets them.
// The caller passes the attempt to agent, or ends it with cancelStart.
func (p *Pipeline) startAttempt(ctx context.Context, t store.Task, n int, role runner.Role, limits budget.Limits, restore bool) (st agentStart, err error) {
	b := p.budgetStart(ctx, t, n, role, limits)
	defer func() {
		if restore && st.waited {
			err = errors.Join(err, p.endBudgetWait(context.WithoutCancel(ctx), t))
			if err != nil && st.id != 0 {
				err = errors.Join(err, p.cancelStart(ctx, st.id))
				st.id = 0
			}
		}
	}()
	slot := AgentSlotFrom(ctx)
	for {
		d, err := p.Store.StartAttemptInBudget(ctx, b)
		if err == nil && d.Verdict == store.BudgetWait {
			slot.Release()
			d, err = p.waitForBudget(ctx, t, b, &st)
			if err == nil && d.Verdict == store.BudgetFits {
				// Checked again once the slot is held: another task may have started first.
				if err = p.acquire(ctx, slot, role); err == nil {
					continue
				}
				if errors.Is(err, ErrAgentsPaused) && ctx.Err() == nil {
					st.paused, st.stop = true, AuthReason(p.runnerName(role))
					return st, nil
				}
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				st.stop = "interrupted"
				return st, nil
			}
			return st, fmt.Errorf("start the %s of attempt %d: %w", role, n, err)
		}
		if d.Verdict == store.BudgetFits {
			st.id = d.AttemptID
			return st, nil
		}
		err = p.blockStart(ctx, t, role, d, &st)
		return st, err
	}
}

// budgetStart is what the budgets are asked before the agent of attempt n of t, which runs
// role under limits, starts.
func (p *Pipeline) budgetStart(ctx context.Context, t store.Task, n int, role runner.Role, limits budget.Limits) store.BudgetStart {
	origin, _ := attemptOrigin(ctx)
	need, _, _ := p.reserve(role, t.Size)
	return store.BudgetStart{
		TaskID: t.ID, N: n, Role: string(role), Origin: origin, Limits: limits, Need: need,
		Task: p.Cfg.Budget.Task, Goal: p.Cfg.Budget.Goal, Count: p.Cfg.Budget.Count,
	}
}

// blockStart records in st why the exhausted budget of d stops t before an agent of role, and
// whose budget it is.
func (p *Pipeline) blockStart(ctx context.Context, t store.Task, role runner.Role, d store.BudgetDecision, st *agentStart) error {
	reason, err := p.budgetBlockReason(ctx, t, role, d)
	if err != nil {
		return err
	}
	st.stop, st.budget = reason, t.ID
	if d.Goal != "" {
		st.budget = d.Goal
	}
	return nil
}

// cancelStart ends an attempt whose agent never ran, so it neither stays running nor
// reserves budget.
func (p *Pipeline) cancelStart(ctx context.Context, id int64) error {
	if err := p.Store.FinishAttempt(context.WithoutCancel(ctx), id, string(runner.StatusError), budget.Usage{}, false, "", ""); err != nil {
		return fmt.Errorf("end attempt row %d, whose agent did not run: %w", id, err)
	}
	return nil
}

// waitForBudget polls the budget check of b until it no longer says to wait, showing the task
// in PhaseBudgetWait. A blocked task (one whose branch is being restacked) keeps its phase and
// reason, which say why it is blocked.
func (p *Pipeline) waitForBudget(ctx context.Context, t store.Task, b store.BudgetStart, st *agentStart) (store.BudgetDecision, error) {
	for {
		d, err := p.Store.CheckBudget(ctx, b)
		if err != nil || d.Verdict != store.BudgetWait {
			return d, err
		}
		if err := p.showBudgetWait(ctx, t, b, d, st); err != nil {
			return d, err
		}
		select {
		case <-ctx.Done():
			return d, ctx.Err()
		case <-time.After(p.budgetPoll()):
		}
	}
}

// showBudgetWait logs the wait once and keeps the task's phase and reason up to date.
func (p *Pipeline) showBudgetWait(ctx context.Context, t store.Task, b store.BudgetStart, d store.BudgetDecision, st *agentStart) error {
	reason := p.budgetWaitReason(d)
	if reason == st.reason {
		return nil
	}
	cur, err := p.Store.GetTask(ctx, t.ID)
	if err != nil {
		return err
	}
	switch {
	case cur.Status == store.TaskBlocked:
	case !st.waited:
		if err := p.Store.SetTaskStatus(ctx, t.ID, cur.Status, store.PhaseBudgetWait, reason); err != nil {
			return err
		}
	case cur.Phase == store.PhaseBudgetWait:
		if err := p.Store.SetTaskReason(ctx, t.ID, reason); err != nil {
			return err
		}
	}
	if !st.waited {
		p.logf("%s a%d %s", t.ID, b.N, reason)
	}
	st.waited, st.reason = true, reason
	return nil
}

// endBudgetWait gives a task still in PhaseBudgetWait the phase and reason of t back.
func (p *Pipeline) endBudgetWait(ctx context.Context, t store.Task) error {
	cur, err := p.Store.GetTask(ctx, t.ID)
	if err != nil {
		return err
	}
	if cur.Phase != store.PhaseBudgetWait {
		return nil
	}
	return p.Store.SetTaskStatus(ctx, t.ID, cur.Status, t.Phase, t.Reason)
}

// budgetWaitReason says which budget a task waits for.
func (p *Pipeline) budgetWaitReason(d store.BudgetDecision) string {
	name, limit := "task", p.Cfg.Budget.Task
	if d.Goal != "" {
		name, limit = "goal", p.Cfg.Budget.Goal
	}
	// Only the units the budget limits are shown.
	amount := func(tokens int64, usd float64) string {
		var parts []string
		if limit.Tokens > 0 {
			parts = append(parts, fmtTokens(tokens)+" tok")
		}
		if limit.USD > 0 {
			parts = append(parts, fmt.Sprintf("$%.2f", usd))
		}
		return strings.Join(parts, " / ")
	}
	return fmt.Sprintf("waiting for the %s budget: spent %s of %s, running attempts may use %s", name,
		amount(d.Spent.Tokens(p.Cfg.Budget.Count), d.Spent.CostUSD), fmtLimits(limit), amount(d.Reserved.Tokens, d.Reserved.USD))
}

// budgetBlockReason says why the budget of d blocks t before an agent of role: what failed in
// the last attempt, the budget and what raises it: a task grant for the task budget, the
// config key for the goal budget.
func (p *Pipeline) budgetBlockReason(ctx context.Context, t store.Task, role runner.Role, d store.BudgetDecision) (string, error) {
	failed, err := p.lastFailure(ctx, t.ID)
	if err != nil {
		return "", err
	}
	if failed != "" {
		failed += "; "
	}
	need, what, user := p.reserve(role, t.Size)
	if d.Goal != "" {
		return fmt.Sprintf("%sgoal budget exhausted for %s: spent %s of %s, %s may use %s; raise [budget.goal] in .mill/config.toml (a task grant does not raise the goal budget)",
			failed, d.Goal, fmtUsage(d.Spent), fmtLimits(p.Cfg.Budget.Goal), user, fmtLimits(need)), nil
	}
	return fmt.Sprintf("%stask budget cannot cover %s: spent %s of %s, %s may use %s; run `mill task grant %s` or press b on it in the dashboard to grant one more attempt",
		failed, what, fmtUsage(d.Spent), fmtLimits(p.Cfg.Budget.Task), user, fmtLimits(need), t.ID), nil
}

// lastFailure says in a few words which check failed the task's last attempt: the gate, the
// verifier or the owns check. It is "" when that attempt did not fail or failed otherwise.
func (p *Pipeline) lastFailure(ctx context.Context, taskID string) (string, error) {
	evs, err := p.Store.TaskEvents(ctx, taskID)
	if err != nil {
		return "", fmt.Errorf("read the events of %s to find what failed its last attempt: %w", taskID, err)
	}
	i := len(evs) - 1
	for ; i >= 0 && evs[i].Kind != "attempt-findings"; i-- {
		// A gate that failed the attempt is followed by its findings, so this one did not.
		if evs[i].Kind == "task-gate" {
			return "", nil
		}
	}
	if i < 0 {
		return "", nil
	}
	var f struct {
		Attempt  int              `json:"attempt"`
		Findings []prompt.Finding `json:"findings"`
	}
	if err := json.Unmarshal(evs[i].Data, &f); err != nil {
		return "", fmt.Errorf("read the findings event %d of %s: %w", evs[i].Seq, taskID, err)
	}
	attempts, err := p.Store.Attempts(ctx, taskID)
	if err != nil {
		return "", fmt.Errorf("read the attempts of %s to find what failed its last attempt: %w", taskID, err)
	}
	for _, a := range attempts {
		if a.N > f.Attempt || a.StartedAt.After(evs[i].At) {
			return "", nil
		}
	}
	for _, c := range []struct {
		name string
		is   func(prompt.Finding) bool
	}{
		{"gate", func(f prompt.Finding) bool { return f.Source == "gate" }},
		{"verifier", func(f prompt.Finding) bool { return f.Source == "verifier" }},
		{"owns check", func(f prompt.Finding) bool {
			return f.Source == "mill" && (strings.HasPrefix(f.Issue, ownsTaskIssue) || strings.HasPrefix(f.Issue, ownsOutsideIssue))
		}},
	} {
		for _, fd := range f.Findings {
			if c.is(fd) {
				return fmt.Sprintf("the %s failed attempt %d", c.name, f.Attempt), nil
			}
		}
	}
	return "", nil
}

// How the issue of an owns finding begins.
const (
	ownsTaskIssue    = "changed a file owned by task "
	ownsOutsideIssue = "changed outside the task's owns"
)
