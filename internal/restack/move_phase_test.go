package restack

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// gmpPhase reads the move phase of the test task's claim.
func gmpPhase(t *testing.T, s *store.Store) string {
	t.Helper()
	claims, err := s.ClaimedTasks(context.Background())
	if err != nil {
		t.Error(err)
		return ""
	}
	c, ok := claims[restackEngTask]
	if !ok {
		t.Errorf("%s holds no claim", restackEngTask)
	}
	return c.MovePhase
}

// gmpRunner reports every agent run before passing it on.
type gmpRunner struct {
	runner.Runner
	seen func(runner.Role)
}

func (r gmpRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	r.seen(req.Role)
	return r.Runner.Run(ctx, req)
}

func TestMovePhaseNamesEachStepAndClearsWhenTheMoveReturns(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		gatePasses bool
		verdict    string
		steps      []string
	}{
		"success": {true, "pass", []string{
			"resolver: resolving conflicts in shared.txt", "gate: gating after rebase", "verifier: verifying after rebase"}},
		"gate fails": {false, "pass", []string{
			"resolver: resolving conflicts in shared.txt", "gate: gating after rebase"}},
		"verifier fails": {true, "fail", []string{
			"resolver: resolving conflicts in shared.txt", "gate: gating after rebase", "verifier: verifying after rebase"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e := restackEngSetup(t, runner.Script{
				runner.RoleResolver: {restackEngResolverStep(map[string]string{"shared.txt": restackEngResolved})},
				runner.RoleVerifier: {restackEngVerdictStep(tc.verdict, "checked")},
			}, tc.gatePasses)
			if err := e.o.Store.ClaimTasks(ctx, store.NewClaimer("restack"), []string{restackEngTask}); err != nil {
				t.Fatal(err)
			}
			var steps []string
			e.o.Pipeline.Runner = gmpRunner{Runner: e.fake, seen: func(role runner.Role) {
				steps = append(steps, string(role)+": "+gmpPhase(t, e.o.Store))
			}}
			inner := e.o.Gate
			e.o.Gate = func(ctx context.Context, tk store.Task, br store.Branch) (gate.Result, error) {
				steps = append(steps, "gate: "+gmpPhase(t, e.o.Store))
				return inner(ctx, tk, br)
			}

			res := e.restackEngMove(t, e.restackEngMoveMain(t, "shared.txt", restackEngMainSide))
			if failed := !tc.gatePasses || tc.verdict != "pass"; res.Blocked != failed {
				t.Fatalf("result = %+v\n%s", res, e.out)
			}
			if !slices.Equal(steps, tc.steps) {
				t.Errorf("phases = %q, want %q", steps, tc.steps)
			}
			if got := gmpPhase(t, e.o.Store); got != "" {
				t.Errorf("phase after Move = %q, want none", got)
			}
		})
	}
}

func TestMovePhaseIsClearedWhenTheCancelledMoveReturnsAnError(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e := restackEngSetup(t, runner.Script{
		runner.RoleResolver: {restackEngResolverStep(map[string]string{"shared.txt": restackEngResolved})},
	}, true)
	if err := e.o.Store.ClaimTasks(ctx, store.NewClaimer("restack"), []string{restackEngTask}); err != nil {
		t.Fatal(err)
	}
	during := ""
	e.o.Pipeline.Runner = gmpRunner{Runner: e.fake, seen: func(runner.Role) {
		during = gmpPhase(t, e.o.Store)
		cancel()
	}}
	tk, err := e.o.Store.GetTask(ctx, restackEngTask)
	if err != nil {
		t.Fatal(err)
	}
	br, err := e.o.Store.GetBranch(ctx, restackEngTask)
	if err != nil {
		t.Fatal(err)
	}
	onto := e.restackEngMoveMain(t, "shared.txt", restackEngMainSide)

	_, err = Move(ctx, e.o, tk, br, Target{Onto: "main", OntoSHA: onto})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Move = %v, want the cancellation", err)
	}
	if want := store.MovePhaseResolving([]string{"shared.txt"}); during != want {
		t.Fatalf("phase while the resolver ran = %q, want %q", during, want)
	}
	if got := gmpPhase(t, e.o.Store); got != "" {
		t.Errorf("phase after Move = %q, want none", got)
	}
}
