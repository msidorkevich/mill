package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// ggApprovedPlan is a plan with a, b <- a, c <- a and d <- c; a carries every optional spec
// field so the graph must read them all from the columns.
func ggApprovedPlan() plan.Plan {
	a, b, c, d := addTaskSpec("a"), addTaskSpec("b"), addTaskSpec("c"), addTaskSpec("d")
	a.Complexity = "high"
	a.ComplexityReason = "touches the schema"
	a.Model = "opus"
	a.Acceptance = []string{"works", "is fast"}
	b.DependsOn = []string{"a"}
	c.DependsOn = []string{"a"}
	d.DependsOn = []string{"c"}
	d.Kind = "docs"
	d.Size = "M"
	return plan.Plan{Goal: "goal", Assumptions: []string{"none"}, Tasks: []taskspec.Spec{a, b, c, d}}
}

// ggApprove creates a goal and approves it with p.
func ggApprove(t *testing.T, s *Store, p plan.Plan) string {
	t.Helper()
	g, err := s.CreateGoal(context.Background(), "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(context.Background(), g.ID, p); err != nil {
		t.Fatal(err)
	}
	return g.ID
}

// ggStoredPlan returns the goal's plan column as stored.
func ggStoredPlan(t *testing.T, s *Store, goalID string) string {
	t.Helper()
	var raw string
	if err := s.DB().QueryRow(`SELECT plan FROM goals WHERE id = ?`, goalID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	return raw
}

func ggIDs(p plan.Plan) []string {
	var ids []string
	for _, t := range p.Tasks {
		ids = append(ids, t.ID)
	}
	return ids
}

func TestGoalGraphMatchesTheEditedJSONPlan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	approved := ggApprovedPlan()
	g := ggApprove(t, s, approved)

	// e depends on b and c, both of depth 1: the tie goes to c, listed last.
	e := addTaskSpec("e")
	e.DependsOn = []string{"b", "c"}
	if _, err := s.AddGoalTask(ctx, g, e, "", plan.Toolchain{}); err != nil {
		t.Fatal(err)
	}
	// d depends on c; adding b stacks it after c, so the tie goes to b.
	if err := s.AddTaskDeps(ctx, TaskID(g, "d"), []string{TaskID(g, "b")}); err != nil {
		t.Fatal(err)
	}
	x := addTaskSpec("x")
	x.DependsOn = []string{"d"}
	if _, err := s.AddGoalTask(ctx, g, x, "", plan.Toolchain{}); err != nil {
		t.Fatal(err)
	}
	if err := s.DropTask(ctx, TaskID(g, "x"), "not needed"); err != nil {
		t.Fatal(err)
	}

	// The JSON plan the same edits made before the task rows were the truth: new tasks
	// appended, added dependencies after the existing ones, dropped tasks kept.
	want := ggApprovedPlan()
	e.ApplyDefaults()
	x.ApplyDefaults()
	want.Tasks = append(want.Tasks, e, x)
	want.Tasks[3].DependsOn = append(want.Tasks[3].DependsOn, "b")
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := plan.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}

	got, err := s.GoalGraph(ctx, g)
	if err != nil {
		t.Fatal(err)
	}
	if got.Goal != "" || len(got.Assumptions) != 0 {
		t.Errorf("goal %q, assumptions %v: want both empty", got.Goal, got.Assumptions)
	}
	if !reflect.DeepEqual(got.Tasks, fixture.Tasks) {
		t.Fatalf("graph tasks:\n%+v\nwant:\n%+v", got.Tasks, fixture.Tasks)
	}
	if ids := ggIDs(got); !reflect.DeepEqual(ids, []string{"a", "b", "c", "d", "e", "x"}) {
		t.Errorf("tasks = %v, want the dropped x included", ids)
	}
	gotOrder, err := got.Order()
	if err != nil {
		t.Fatal(err)
	}
	wantOrder, err := fixture.Order()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Errorf("Order = %v, want %v", gotOrder, wantOrder)
	}
	for _, id := range ggIDs(fixture) {
		if a, b := got.DeepestParent(id), fixture.DeepestParent(id); a != b {
			t.Errorf("DeepestParent(%s) = %q, want %q", id, a, b)
		}
		for _, other := range ggIDs(fixture) {
			if a, b := got.DependsOn(id, other), fixture.DependsOn(id, other); a != b {
				t.Errorf("DependsOn(%s, %s) = %v, want %v", id, other, a, b)
			}
		}
	}
	if p := got.DeepestParent("e"); p != "c" {
		t.Errorf("DeepestParent(e) = %q, want c (tie broken by dependency order)", p)
	}
	if p := got.DeepestParent("d"); p != "b" {
		t.Errorf("DeepestParent(d) = %q, want b (added dependency stacks last)", p)
	}
}

func TestGoalGraphRefusesMissingAndDraftGoals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	if _, err := s.GoalGraph(ctx, "g9"); !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "g9") {
		t.Fatalf("missing goal err = %v, want not found naming g9", err)
	}
	draft, err := s.CreateGoal(ctx, "draft", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.GoalGraph(ctx, draft.ID)
	if err == nil || !strings.Contains(err.Error(), "draft has no task rows") ||
		!strings.Contains(err.Error(), "mill plan show") {
		t.Fatalf("draft err = %v, want one pointing to mill plan show", err)
	}
}

func TestApprovedGoalPlanIsNeverRewritten(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := ggApprove(t, s, ggApprovedPlan())
	approved, err := json.Marshal(ggApprovedPlan())
	if err != nil {
		t.Fatal(err)
	}
	check := func(step string) {
		t.Helper()
		if got := ggStoredPlan(t, s, g); got != string(approved) {
			t.Fatalf("after %s goals.plan = %s, want the approved plan %s", step, got, approved)
		}
	}
	check("ApproveGoal")
	if _, err := s.AddGoalTask(ctx, g, addTaskSpec("e"), "", plan.Toolchain{}); err != nil {
		t.Fatal(err)
	}
	check("AddGoalTask")
	upd := addTaskSpec("b")
	upd.Spec = "new body"
	if err := s.UpdateGoalTaskSpec(ctx, TaskID(g, "b"), upd); err != nil {
		t.Fatal(err)
	}
	check("UpdateGoalTaskSpec")
	if err := s.AddTaskDeps(ctx, TaskID(g, "e"), []string{TaskID(g, "d")}); err != nil {
		t.Fatal(err)
	}
	check("AddTaskDeps")
}

func TestCorruptApprovedPlanDoesNotStopRowEdits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := ggApprove(t, s, ggApprovedPlan())
	if _, err := s.DB().Exec(`UPDATE goals SET plan = '{"tasks": [corrupt' WHERE id = ?`, g); err != nil {
		t.Fatal(err)
	}
	e := addTaskSpec("e")
	e.DependsOn = []string{"a"}
	if _, err := s.AddGoalTask(ctx, g, e, "", plan.Toolchain{}); err != nil {
		t.Fatalf("AddGoalTask: %v", err)
	}
	upd := addTaskSpec("b")
	upd.Spec = "new body"
	if err := s.UpdateGoalTaskSpec(ctx, TaskID(g, "b"), upd); err != nil {
		t.Fatalf("UpdateGoalTaskSpec: %v", err)
	}
	if err := s.AddTaskDeps(ctx, TaskID(g, "e"), []string{TaskID(g, "d")}); err != nil {
		t.Fatalf("AddTaskDeps: %v", err)
	}
	got, err := s.GoalGraph(ctx, g)
	if err != nil {
		t.Fatalf("GoalGraph: %v", err)
	}
	if ids := ggIDs(got); !reflect.DeepEqual(ids, []string{"a", "b", "c", "d", "e"}) {
		t.Fatalf("tasks = %v", ids)
	}
	if got.Tasks[1].Spec != "new body" || !reflect.DeepEqual(got.Tasks[1].DependsOn, []string{"a"}) {
		t.Errorf("b = %+v", got.Tasks[1])
	}
	if !reflect.DeepEqual(got.Tasks[4].DependsOn, []string{"a", "d"}) {
		t.Errorf("e depends on %v, want [a d]", got.Tasks[4].DependsOn)
	}
}
