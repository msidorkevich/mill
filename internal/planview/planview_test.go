package planview

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func draftGoal(t *testing.T, s *store.Store, tasks ...taskspec.Spec) store.Goal {
	t.Helper()
	data, err := json.Marshal(plan.Plan{Goal: "g", Tasks: tasks})
	if err != nil {
		t.Fatal(err)
	}
	g, err := s.CreateGoal(context.Background(), "g", data)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func spec(id string, deps ...string) taskspec.Spec {
	return taskspec.Spec{ID: id, Title: "title " + id, Kind: "implement", Spec: "spec " + id,
		Acceptance: []string{"ok"}, Checks: []string{"go test ./" + id}, Owns: []string{id + "/**"},
		DependsOn: deps, Size: "S", Complexity: "low"}
}

func TestPlannedReturnsTasksInPlanOrderWithDetails(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	g := draftGoal(t, s, spec("b", "a"), spec("a"))
	cfg := config.Default()
	got, err := Planned(context.Background(), cfg, s, g)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "a" || got[1].ID != "b" {
		t.Fatalf("tasks = %+v, want a then b", got)
	}
	b := got[1]
	wantModel, _ := cfg.TaskModel("S", "low", "")
	if b.Title != "title b" || b.Size != "S" || b.Spec != "spec b" || b.Model != wantModel ||
		strings.Join(b.DependsOn, ",") != "a" || strings.Join(b.Owns, ",") != "b/**" ||
		strings.Join(b.Checks, ",") != "go test ./b" {
		t.Fatalf("task b = %+v", b)
	}
	if b.CostBasis != "budget" {
		t.Fatalf("basis = %q, want budget", b.CostBasis)
	}
}

func seedPast(t *testing.T, s *store.Store, model string, costs ...float64) {
	t.Helper()
	ctx := context.Background()
	for i, cost := range costs {
		id := fmt.Sprintf("past%d", i)
		if err := s.CreateTask(ctx, taskspec.Spec{ID: id, Title: id, Kind: "implement", Size: "S", Complexity: "low"}); err != nil {
			t.Fatal(err)
		}
		aid, err := s.StartAttempt(ctx, id, 1, store.RoleImplementer)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetAttemptModel(ctx, aid, model, "test"); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishAttempt(ctx, aid, "ok", budget.Usage{CostUSD: cost}, false, "", ""); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, s, id, store.TaskLanded)
	}
}

func TestPlannedCostUsesStatsWithEnoughPastTasks(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	cfg := config.Default()
	model, _ := cfg.TaskModel("S", "low", "")
	seedPast(t, s, model, 0.2, 0.4, 0.6)
	got, err := Planned(context.Background(), cfg, s, draftGoal(t, s, spec("a")))
	if err != nil {
		t.Fatal(err)
	}
	c := got[0]
	if c.CostBasis != "stats" || c.CostTasks != 3 || c.CostLowUSD == nil || c.CostHighUSD == nil {
		t.Fatalf("cost = %+v, want stats from 3 tasks", c)
	}
	if d := *c.CostLowUSD - 0.3; d > 1e-9 || d < -1e-9 {
		t.Fatalf("low = %v, want 0.3", *c.CostLowUSD)
	}
}

func TestPlannedCostUsesBudgetWithTooFewPastTasks(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	cfg := config.Default()
	model, _ := cfg.TaskModel("S", "low", "")
	seedPast(t, s, model, 0.2, 0.4)
	got, err := Planned(context.Background(), cfg, s, draftGoal(t, s, spec("a")))
	if err != nil {
		t.Fatal(err)
	}
	if got[0].CostBasis != "budget" || got[0].CostTasks != 0 {
		t.Fatalf("cost = %+v, want budget", got[0])
	}
}

func TestPlannedUnreadablePlanNamesGoalAndPlanEdit(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	g := draftGoal(t, s, spec("a"))
	g.Plan = json.RawMessage(`{"tasks": 5`)
	_, err := Planned(context.Background(), config.Default(), s, g)
	if err == nil || !strings.Contains(err.Error(), g.ID) || !strings.Contains(err.Error(), "mill plan edit "+g.ID) {
		t.Fatalf("err = %v, want goal id and mill plan edit", err)
	}
}
