package restack

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// restackEngBudgetCases are the budgets that can stop an agent of a move of g1/a, whose
// implementer spent $1, and the task or goal each names.
var restackEngBudgetCases = []struct {
	name, ref string
	limit     func(*config.Config)
}{
	{"task budget", "g1/a", func(c *config.Config) { c.Budget.Task = budget.Limits{USD: 1.01} }},
	{"goal budget", "g1", func(c *config.Config) { c.Budget.Goal = budget.Limits{USD: 1.01} }},
}

// restackEngBudgetSetup is a conflicting move whose resolver and verifier would succeed.
func restackEngBudgetSetup(t *testing.T) (*restackEngEnv, string) {
	t.Helper()
	e := restackEngSetup(t, runner.Script{
		runner.RoleResolver: {restackEngResolverStep(map[string]string{"shared.txt": restackEngResolved})},
		runner.RoleVerifier: {restackEngVerdictStep("pass", "fine")},
	}, true)
	e.o.Pipeline.Cfg.Budget.Attempt = budget.Limits{USD: 0.5}
	e.o.Pipeline.Cfg.Budget.Size = nil
	return e, e.restackEngMoveMain(t, "shared.txt", restackEngMainSide)
}

func (e *restackEngEnv) restackEngClear(t *testing.T) *store.BlockClear {
	t.Helper()
	tk, err := e.o.Store.GetTask(context.Background(), restackEngTask)
	if err != nil {
		t.Fatal(err)
	}
	return tk.BlockClear
}

func TestMoveBudgetBlockRecordsClearKind(t *testing.T) {
	t.Parallel()
	for _, tc := range restackEngBudgetCases {
		for _, step := range []runner.Role{runner.RoleResolver, runner.RoleVerifier} {
			t.Run(tc.name+" before the "+string(step), func(t *testing.T) {
				t.Parallel()
				e, onto := restackEngBudgetSetup(t)
				if step == runner.RoleResolver {
					tc.limit(&e.o.Pipeline.Cfg)
				} else {
					// The gate runs between the resolver and the verifier.
					run := e.o.Gate
					e.o.Gate = func(ctx context.Context, tk store.Task, br store.Branch) (gate.Result, error) {
						tc.limit(&e.o.Pipeline.Cfg)
						return run(ctx, tk, br)
					}
				}
				res := e.restackEngMove(t, onto)
				e.restackEngAssertBlocked(t, res, "failed at the "+string(step), "it stopped: ")
				e.restackEngAssertUnchanged(t)
				if n := e.restackEngCalls(step); n != 0 {
					t.Errorf("%s calls = %d, want 0", step, n)
				}
				want := store.BlockClear{Kind: store.ClearBudget, Ref: tc.ref}
				if c := e.restackEngClear(t); c == nil || *c != want || res.BudgetRef != tc.ref {
					t.Errorf("clear = %+v, result budget %q, want %+v", c, res.BudgetRef, want)
				}
			})
		}
	}
}

func TestMoveReturnConflictNamesTheBudget(t *testing.T) {
	t.Parallel()
	for _, tc := range restackEngBudgetCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, onto := restackEngBudgetSetup(t)
			tc.limit(&e.o.Pipeline.Cfg)
			e.o.ReturnConflict = true
			res := e.restackEngMove(t, onto)
			if res.Blocked || res.BudgetRef != tc.ref || strings.Join(res.Conflict, ",") != "shared.txt" {
				t.Errorf("result = %+v, want the conflict in shared.txt and budget %s", res, tc.ref)
			}
			if c := e.restackEngClear(t); c != nil {
				t.Errorf("clear = %+v, want none: the task is not blocked", *c)
			}
		})
	}
}

func TestMoveBlockedAgainForAnotherCauseDropsTheBudget(t *testing.T) {
	t.Parallel()
	e, onto := restackEngBudgetSetup(t)
	restackEngBudgetCases[0].limit(&e.o.Pipeline.Cfg)
	e.restackEngMove(t, onto)
	if c := e.restackEngClear(t); c == nil || c.Kind != store.ClearBudget {
		t.Fatalf("clear = %+v, want budget", c)
	}
	e.o.Pipeline = nil // no resolver: the conflict itself blocks the next move
	e.restackEngAssertBlocked(t, e.restackEngMove(t, onto), "no resolver runs")
	if c := e.restackEngClear(t); c != nil {
		t.Errorf("clear = %+v, want none: a budget does not clear a conflict", *c)
	}
}
