package pipeline

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// landedFix creates a landed goal that fixes tests; its one task landed in commit.
func landedFix(t *testing.T, s *store.Store, commit string, tests ...string) string {
	t.Helper()
	ctx := context.Background()
	names := []store.FlakyName{}
	for _, n := range tests {
		names = append(names, store.FlakyName{Kind: store.FlakyTest, Name: n})
	}
	pl := plan.Plan{Goal: "Fix it", Assumptions: []string{}, Tasks: []taskspec.Spec{
		{ID: "fix", Title: "Fix it", Kind: "test", Spec: "x", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"}}}
	_, id, err := s.ProposeFlakyFix(ctx, "seen", names, func([]store.FlakyName) (string, json.RawMessage, error) {
		raw, err := json.Marshal(pl)
		return "Fix it", raw, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, id, pl); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, id+"/fix", store.TaskLanded)
	if err := s.SetGoalStatus(ctx, id, store.GoalLanded, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, "task-landed", id, id+"/fix", map[string]string{"commit": commit, "method": "squash"}); err != nil {
		t.Fatal(err)
	}
	return id
}

// landedFixTask is task "one", whose gate is flaky in TestX, with a landed fix its branch lacks.
func landedFixTask(t *testing.T) *env {
	t.Helper()
	cmd, _ := flakyBlockCmd(t, "TestX")
	e := setup(t, cmd, flakyBlockScript(1), nil)
	flakyBlockBase(t, e, "TestX")
	e.task(t, "one")
	// A commit on no branch: the base is behind the fix.
	sha, err := gitx.Run(context.Background(), e.root, "-c", "user.name=t", "-c", "user.email=t@t", "commit-tree", "-p", "HEAD", "-m", "fix", "HEAD^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	landedFix(t, e.p.Store, sha, "TestX")
	return e
}

func landedFixWantEvent(t *testing.T, e *env) {
	t.Helper()
	evs := e.events(t, "one", "gate-flaky-blocked")
	if len(evs) != 1 {
		t.Fatalf("gate-flaky-blocked events = %v, want one", evs)
	}
	if pending, err := FlakyBlockPending(context.Background(), e.p.Store, "one"); err != nil || !pending {
		t.Errorf("FlakyBlockPending = %v, %v; want the next run to start with the gate", pending, err)
	}
	if goals := flakyBlockGoals(t, e); len(goals) != 1 {
		t.Errorf("goals = %+v, want only the landed one", goals)
	}
}

func TestLandedFixSendsTheTaskOfASchedulerBackToPending(t *testing.T) {
	t.Parallel()
	e := landedFixTask(t)
	out, err := e.p.Run(WithFixMove(context.Background()), "one")
	if err != nil {
		t.Fatal(err)
	}
	reason := "flaky test TestX is fixed on main (g1); moving onto it"
	tk, err := e.p.Store.GetTask(context.Background(), "one")
	if err != nil || tk.Status != store.TaskPending || tk.Reason != reason {
		t.Fatalf("task = %s: %s, %v; want pending: %s\n%s", tk.Status, tk.Reason, err, reason, e.out)
	}
	if out.Status != store.TaskPending || out.Reason != reason || len(out.FixLanded) != 1 || out.FixLanded[0] != "g1" {
		t.Errorf("outcome = %+v", out)
	}
	landedFixWantEvent(t, e)
}

func TestLandedFixBlocksARunWithoutAScheduler(t *testing.T) {
	t.Parallel()
	e := landedFixTask(t)
	flakyBlockWant(t, e, "one", e.run(t, "one"), "flaky test TestX is fixed on main (g1); retry this task")
	landedFixWantEvent(t, e)
}
