package publish

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
)

// flakyGoalApproved approves t1 and returns its row.
func flakyGoalApproved(t *testing.T, o Options) store.Task {
	t.Helper()
	ctx := context.Background()
	if err := o.Store.ApproveTask(ctx, "t1", 1); err != nil {
		t.Fatal(err)
	}
	tk, err := o.Store.GetTask(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

// flakyGoalGoals returns every goal of the store.
func flakyGoalGoals(t *testing.T, o Options) []store.Goal {
	t.Helper()
	goals, err := o.Store.ListGoals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return goals
}

func TestGateAtHeadFlakyTestGetsOneDraftFixGoal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, phase := range []string{"publish", "sync", "keeper", "rebase"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			o, _, br, _ := flakyFixture(t, "exit 0")
			before := flakyGoalApproved(t, o)
			for range 2 { // the second flake finds the goal of the first
				if g, err := GateAtHead(ctx, o, before, br, phase); err != nil || !g.Passed {
					t.Fatalf("gate = %+v, %v; want a pass", g, err)
				}
			}
			after, err := o.Store.GetTask(ctx, "t1")
			if err != nil {
				t.Fatal(err)
			}
			if after.Status != store.TaskVerified || after.Phase != before.Phase || !after.Approved || after.ApprovedAttempt != 1 {
				t.Errorf("task = %+v, want it verified and approved as before", after)
			}
			goals := flakyGoalGoals(t, o)
			if len(goals) != 1 || goals[0].Status != store.GoalDraft || goals[0].Title != "Fix the flaky test TestA" {
				t.Fatalf("goals = %+v, want one draft to fix TestA", goals)
			}
			p, err := plan.Parse(goals[0].Plan)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Validate(plan.Options{}); err != nil {
				t.Fatalf("the stored plan is not valid: %v", err)
			}
			log := filepath.Join(o.Paths.Runs, "t1", phase, "gate-1.log")
			for _, want := range []string{"the test TestA.", "task t1, the " + phase + " gate", log, "    FAIL\n", "flaky in 0 earlier gate(s)"} {
				if !strings.Contains(p.Tasks[0].Spec, want) {
					t.Errorf("spec lacks %q:\n%s", want, p.Tasks[0].Spec)
				}
			}
			if out := o.Out.(*bytes.Buffer).String(); strings.Count(out, "created goal g1 (draft): Fix the flaky test TestA") != 1 {
				t.Errorf("output names the new goal not exactly once:\n%s", out)
			}
		})
	}
}

func TestPublishWithAFlakyGatePublishesAndCreatesAFixGoal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, _, br, _ := flakyFixture(t, "exit 0")
	flakyGoalApproved(t, o)
	br.GateSHA = ""
	if err := o.Store.SetBranchGate(ctx, "t1", ""); err != nil {
		t.Fatal(err)
	}
	res, err := Publish(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if res.SHA == "" || res.GateRerun == nil || !res.GateRerun.Passed {
		t.Errorf("result = %+v, want it published on a passed gate", res)
	}
	if goals := flakyGoalGoals(t, o); len(goals) != 1 {
		t.Errorf("goals = %+v, want one", goals)
	}
}

func TestGateAtHeadFlakyGatePassesWhenTheFixGoalCannotBeCreated(t *testing.T) {
	t.Parallel()
	o, _, br, _ := flakyFixture(t, "exit 0")
	tk := flakyGoalApproved(t, o)
	if _, err := o.Store.DB().Exec(`DROP TABLE flaky_fixes`); err != nil {
		t.Fatal(err)
	}
	g, err := GateAtHead(context.Background(), o, tk, br, "sync")
	if err != nil || !g.Passed {
		t.Fatalf("gate = %+v, %v; want a pass", g, err)
	}
	if goals := flakyGoalGoals(t, o); len(goals) != 0 {
		t.Errorf("goals = %+v, want none", goals)
	}
	out := o.Out.(*bytes.Buffer).String()
	if !strings.Contains(out, "no such table: flaky_fixes") || !strings.Contains(out, "plan the fix by hand") {
		t.Errorf("output hides the error:\n%s", out)
	}
	if evs := flakyEvents(t, o.Store); len(evs) != 1 {
		t.Errorf("gate-flaky events = %d, want 1", len(evs))
	}
}

// flakyGoalCancelOut cancels the gate when the flaky line is printed, before a goal is
// proposed.
type flakyGoalCancelOut struct {
	bytes.Buffer
	cancel func()
}

func (w *flakyGoalCancelOut) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("gate flaky")) {
		w.cancel()
	}
	return w.Buffer.Write(p)
}

func TestGateAtHeadFlakyGateInterruptedProposesNothing(t *testing.T) {
	t.Parallel()
	o, tk, br, _ := flakyFixture(t, "exit 0")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &flakyGoalCancelOut{cancel: cancel}
	o.Out = out
	// Interrupted after the re-run: the outcome is the gate's own business.
	_, _ = GateAtHead(ctx, o, tk, br, "sync")
	if evs := flakyEvents(t, o.Store); len(evs) != 1 {
		t.Fatalf("gate-flaky events = %d, want 1:\n%s", len(evs), out.String())
	}
	if goals := flakyGoalGoals(t, o); len(goals) != 0 || strings.Contains(out.String(), "by hand") {
		t.Errorf("goals = %+v, want none from an interrupted gate:\n%s", goals, out.String())
	}
}
