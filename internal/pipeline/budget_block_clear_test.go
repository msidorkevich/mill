package pipeline

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// wantBudgetClear requires the blocked task id to wait for the budget of ref.
func wantBudgetClear(t *testing.T, e *env, id, ref string) {
	t.Helper()
	if c := blockedClear(t, e, id); *c != (store.BlockClear{Kind: store.ClearBudget, Ref: ref}) {
		t.Fatalf("clear = %+v, want budget with ref %s\n%s", *c, ref, e.out)
	}
}

func TestBudgetBlockRecordsClearKind(t *testing.T) {
	t.Parallel()
	// An attempt may use 0.5, the verifier 0.25, and the implementer spends 0.4.
	for _, tc := range []struct {
		name       string
		task, goal float64
		id, ref    string
	}{
		{"task budget before the implementer", 0.1, 0, "g1/a", "g1/a"},
		{"task budget before the verifier", 0.6, 0, "g1/a", "g1/a"},
		{"goal budget before the implementer", 0, 0.1, "g1/a", "g1"},
		{"goal budget before the verifier", 0, 0.6, "g1/a", "g1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := setup(t, "true", spendingScript(), stepBudgets(tc.task, tc.goal))
			e.goal(t, nil)
			e.run(t, tc.id)
			wantBudgetClear(t, e, tc.id, tc.ref)
		})
	}
}

func TestBudgetBlockRecordsClearKindWhenTheResolverCannotStart(t *testing.T) {
	t.Parallel()
	// The base changes while the implementer runs, and what is left of the task budget does
	// not cover the resolver.
	e, _ := rbrSetup(t, "true", "README", "from base\n", 2, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"README": "from task\n"}, budget.Usage{CostUSD: 0.4})},
		runner.RoleResolver:    {rbrResolved()},
	})
	e.p.Cfg = configWith(e.p.Cfg, stepBudgets(0.6, 0))
	e.run(t, "t")
	wantBudgetClear(t, e, "t", "t")
	if n := len(prompts(e.fake, runner.RoleResolver)); n != 0 {
		t.Fatalf("resolver calls = %d, want 0", n)
	}
}

func TestBudgetBlockRecordsClearKindAfterSleptAttempt(t *testing.T) {
	t.Parallel()
	e := sleepEnv(t, spendingScript(), 1, func(c *sleepClock, e *env) func(context.Context) (runner.Result, bool) {
		return func(context.Context) (runner.Result, bool) {
			c.sleep()
			return runner.Result{}, false // the fake answers; the machine slept meanwhile
		}
	})
	e.p.Cfg = configWith(e.p.Cfg, stepBudgets(0.6, 0))
	e.run(t, "t1")
	wantBudgetClear(t, e, "t1", "t1")
}

// configWith returns c changed by change.
func configWith(c config.Config, change func(*config.Config)) config.Config {
	change(&c)
	return c
}
