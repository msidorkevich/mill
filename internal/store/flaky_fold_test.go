package store

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// flakyFoldGoal creates a goal drafted to fix name, with the drafted event's packages, test
// files and call paths, and approves it when approve is set.
func flakyFoldGoal(t *testing.T, s *Store, name string, approve bool, drafted FlakyFixDraftedData) string {
	t.Helper()
	ctx := context.Background()
	spec := taskspec.Spec{ID: "fix", Title: "Fix " + name, Kind: "test", Spec: "Fix the test " + name + "."}
	spec.ApplyDefaults()
	p := plan.Plan{Goal: "Fix " + name, Assumptions: []string{}, Tasks: []taskspec.Spec{spec}}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	_, id, err := s.ProposeFlakyFix(ctx, "t1", []FlakyName{flakyGoalTest(name)}, func([]FlakyName) (string, json.RawMessage, error) {
		return p.Goal, raw, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if id == "" {
		t.Fatalf("no goal created for %s", name)
	}
	drafted.ForTask = "t1"
	if _, err := s.AppendEvent(ctx, "flaky-fix-drafted", id, "", drafted); err != nil {
		t.Fatal(err)
	}
	if approve {
		if err := s.ApproveGoal(ctx, id, p); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func flakyFoldEvents(t *testing.T, s *Store, goalID string) []FlakyFixFoldedData {
	t.Helper()
	evs, err := s.queryEvents(context.Background(), `SELECT seq, at, kind, COALESCE(goal_id, ''), COALESCE(task_id, ''), data
		FROM events WHERE kind = 'flaky-fix-folded' AND goal_id = ? ORDER BY seq`, goalID)
	if err != nil {
		t.Fatal(err)
	}
	var out []FlakyFixFoldedData
	for _, e := range evs {
		var d FlakyFixFoldedData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func flakyFoldSpec(t *testing.T, s *Store, taskID string) string {
	t.Helper()
	task, err := s.GetTask(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	return task.Spec.Spec
}

var flakyFoldFailure = FoldedFailure{
	Test: "TestB/sub", Package: "example.com/m/internal/b", TestFile: "internal/b/b_test.go",
	CallPath: "b.Run -> b.wait", Log: "--- FAIL: TestB/sub\n    b_test.go:12: timed out\n",
}

func TestOpenFlakyFixGoalsListsOpenGoalsWithDraftedDataAndFolds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	open := flakyFoldGoal(t, s, "TestA", true, FlakyFixDraftedData{
		Packages: []string{"example.com/m/internal/a"}, TestFiles: []string{"internal/a/a_test.go"},
		CallPaths: []string{"a.Run -> a.lock"},
	})
	draft := flakyFoldGoal(t, s, "TestD", false, FlakyFixDraftedData{})
	landed := flakyFoldGoal(t, s, "TestL", true, FlakyFixDraftedData{})
	if err := s.SetGoalStatus(ctx, landed, GoalLanded, ""); err != nil {
		t.Fatal(err)
	}
	dropped := flakyFoldGoal(t, s, "TestX", true, FlakyFixDraftedData{})
	if _, err := s.DropGoal(ctx, dropped, "not needed"); err != nil {
		t.Fatal(err)
	}
	allTasksDropped := flakyFoldGoal(t, s, "TestY", true, FlakyFixDraftedData{})
	if err := s.DropTask(ctx, allTasksDropped+"/fix", "not needed"); err != nil {
		t.Fatal(err)
	}
	// A goal not drafted as a flaky fix is left out.
	if _, err := s.CreateGoal(ctx, "other", json.RawMessage(`{"goal":"other"}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.FoldFlakyFailure(ctx, open, flakyFoldFailure); err != nil {
		t.Fatal(err)
	}

	got, err := s.OpenFlakyFixGoals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []FlakyFixGoal{
		{
			ID: open, Status: GoalApproved,
			FlakyNames: []FlakyName{flakyGoalTest("TestA"), flakyGoalTest("TestB")},
			Packages:   []string{"example.com/m/internal/a", "example.com/m/internal/b"},
			TestFiles:  []string{"internal/a/a_test.go", "internal/b/b_test.go"},
			CallPaths:  []string{"a.Run -> a.lock", "b.Run -> b.wait"},
		},
		{ID: draft, Status: GoalDraft, FlakyNames: []FlakyName{flakyGoalTest("TestD")}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("OpenFlakyFixGoals =\n%+v\nwant\n%+v", got, want)
	}
}

func TestFlakyFoldAddsTheFailureToTheOpenTaskWithOneEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	id := flakyFoldGoal(t, s, "TestA", true, FlakyFixDraftedData{})
	if err := s.FoldFlakyFailure(ctx, id, flakyFoldFailure); err != nil {
		t.Fatal(err)
	}
	spec := flakyFoldSpec(t, s, id+"/fix")
	if !strings.HasPrefix(spec, "Fix the test TestA.") {
		t.Errorf("spec lost its text:\n%s", spec)
	}
	for _, want := range []string{"Test: TestB/sub", "Package: example.com/m/internal/b", "Test file: internal/b/b_test.go",
		"Call path: b.Run -> b.wait", "    b_test.go:12: timed out"} {
		if !strings.Contains(spec, want) {
			t.Errorf("spec lacks %q:\n%s", want, spec)
		}
	}
	want := []FlakyFixFoldedData{{Task: id + "/fix", Test: "TestB/sub", Package: "example.com/m/internal/b",
		TestFile: "internal/b/b_test.go", CallPath: "b.Run -> b.wait", Log: flakyFoldFailure.Log}}
	if got := flakyFoldEvents(t, s, id); !reflect.DeepEqual(got, want) {
		t.Fatalf("flaky-fix-folded events = %+v, want %+v", got, want)
	}
}

func TestFlakyFoldIntoADraftGoalAddsTheFailureToItsPlannedTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	id := flakyFoldGoal(t, s, "TestA", false, FlakyFixDraftedData{})
	if err := s.FoldFlakyFailure(ctx, id, flakyFoldFailure); err != nil {
		t.Fatal(err)
	}
	g, err := s.GetGoal(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var p plan.Plan
	if err := json.Unmarshal(g.Plan, &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Tasks) != 1 || !strings.Contains(p.Tasks[0].Spec, "Test: TestB/sub") {
		t.Fatalf("plan tasks = %+v, want the fix task with TestB/sub folded in", p.Tasks)
	}
	if got := flakyFoldEvents(t, s, id); len(got) != 1 || got[0].Task != id+"/fix" {
		t.Fatalf("flaky-fix-folded events = %+v, want one for %s/fix", got, id)
	}
}

func TestFlakyFoldRefusesALandedOrDroppedGoalAndChangesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, c := range map[string]struct {
		close func(s *Store, id string) error
		want  string
	}{
		"landed":  {func(s *Store, id string) error { return s.SetGoalStatus(ctx, id, GoalLanded, "") }, "is landed"},
		"dropped": {func(s *Store, id string) error { _, err := s.DropGoal(ctx, id, "not needed"); return err }, "is dropped"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			id := flakyFoldGoal(t, s, "TestA", true, FlakyFixDraftedData{})
			if err := c.close(s, id); err != nil {
				t.Fatal(err)
			}
			before := flakyFoldSpec(t, s, id+"/fix")
			err := s.FoldFlakyFailure(ctx, id, flakyFoldFailure)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("FoldFlakyFailure = %v, want an error saying the goal %s", err, c.want)
			}
			if after := flakyFoldSpec(t, s, id+"/fix"); after != before {
				t.Errorf("spec changed:\n%s", after)
			}
			if got := flakyFoldEvents(t, s, id); len(got) != 0 {
				t.Errorf("flaky-fix-folded events = %+v, want none", got)
			}
		})
	}
}
