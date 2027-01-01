package taskmove

import (
	"context"
	"errors"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

func TestMoveBudgetBlockRecordsClearKind(t *testing.T) {
	t.Parallel()
	linear := func(t *testing.T) (*tmsEnv, string) { return tmsLinear(t, "shared.txt") }
	fanIn := func(t *testing.T) (*tmsEnv, string) {
		return tmsFanInConflict(t, runner.Script{runner.RoleResolver: {tmsResolvedShared}}), tmsFanIn
	}
	task := func(c *config.Config, l budget.Limits) { c.Budget.Task = l }
	goal := func(c *config.Config, l budget.Limits) { c.Budget.Goal = l }
	// An attempt may use $0.50 and the resolver spends $0.40: a budget of $0.10 does not cover
	// the resolver, one of $0.51 covers it and not the verifier.
	for _, tc := range []struct {
		name    string
		setup   func(*testing.T) (*tmsEnv, string)
		limit   func(*config.Config, budget.Limits)
		usd     float64
		restack bool // the task is blocked by an earlier restack
		goal    bool
		calls   int
	}{
		{"task budget before the resolver", linear, task, 0.1, false, false, 0},
		{"goal budget before the resolver", linear, goal, 0.1, false, true, 0},
		{"task budget before the verifier", linear, task, 0.51, false, false, 1},
		{"fan-in, task budget before the resolver", fanIn, task, 0.1, false, false, 0},
		{"fan-in, goal budget before the resolver", fanIn, goal, 0.1, false, true, 0},
		{"fan-in, task budget before the verifier", fanIn, task, 0.51, false, false, 1},
		{"fan-in blocked by a restack, task budget before the resolver", fanIn, task, 0.1, true, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e, id := tc.setup(t)
			spending := tmsResolvedShared
			spending.Usage = []budget.Usage{{CostUSD: 0.4}}
			e.fake = runner.NewFake(runner.Script{runner.RoleResolver: {spending}})
			e.rv.Pipeline.Runner = e.fake
			c := &e.rv.Pipeline.Cfg
			c.Budget.Attempt, c.Budget.Size = budget.Limits{USD: 0.5}, nil
			tc.limit(c, budget.Limits{USD: tc.usd})
			if tc.restack {
				if err := e.s.BlockRestack(ctx, id, store.TaskVerified, "an earlier restack failed"); err != nil {
					t.Fatal(err)
				}
			}

			_, err := e.tmsMove(t, id)
			want := store.BlockClear{Kind: store.ClearBudget, Ref: id}
			if tc.goal {
				want.Ref, _ = store.SplitTaskID(id)
			}
			var be *BlockedError
			if !errors.As(err, &be) || be.BudgetRef != want.Ref {
				t.Fatalf("Move = %v, want a *BlockedError with budget %s", err, want.Ref)
			}
			tk, err := e.s.GetTask(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if tk.Status != store.TaskBlocked || (tk.RestackBlockedFrom != "") != tc.restack || tk.BlockClear == nil || *tk.BlockClear != want {
				t.Errorf("task = %s (restack from %q), clear %+v, want blocked with %+v: %s", tk.Status, tk.RestackBlockedFrom, tk.BlockClear, want, tk.Reason)
			}
			if n := len(e.fake.Calls()); n != tc.calls {
				t.Errorf("runner calls = %d, want %d", n, tc.calls)
			}
		})
	}
}
