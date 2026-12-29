package tui

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/planview"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

func tptF(v float64) *float64 { return &v }

// tptModel returns a dashboard over a store with one draft goal (selected) whose plan is p, and
// a count of the Planned calls.
func tptModel(t *testing.T, planned func(store.Goal) ([]planview.Task, error)) (*Model, *store.Store, store.Goal, *atomic.Int32) {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g, err := s.CreateGoal(ctx, "Draft thing", tptPlan(t, "a"))
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	m := New(Options{
		Store:    s,
		Paths:    project.PathsAt(t.TempDir()),
		Runner:   NewFakeRunner(),
		Now:      func() time.Time { return clock },
		Getenv:   func(string) string { return "" },
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
		Planned: func(_ context.Context, g store.Goal) ([]planview.Task, error) {
			calls.Add(1)
			return planned(g)
		},
	})
	m.Update(tea.WindowSizeMsg{Width: 240, Height: 50})
	asyncTick(m, clock)
	return m, s, g, &calls
}

func tptPlan(t *testing.T, ids ...string) []byte {
	t.Helper()
	var specs []taskspec.Spec
	for _, id := range ids {
		specs = append(specs, spec(id))
	}
	data, err := json.Marshal(plan.Plan{Goal: "Draft thing", Tasks: specs})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func tptTasks(g store.Goal) ([]planview.Task, error) {
	return []planview.Task{
		{ID: "a", Size: "S", Model: "sonnet", CostLowUSD: tptF(0.5), CostHighUSD: tptF(1.5)},
		{ID: "b", Size: "M", Model: "opus", DependsOn: []string{"a"}, CostLowUSD: tptF(1), CostHighUSD: tptF(3)},
	}, nil
}

func TestPlannedTasksListsEachTaskOfADraftGoal(t *testing.T) {
	t.Parallel()
	m, _, _, _ := tptModel(t, tptTasks)
	v := screen(m)
	for _, want := range []string{
		"planned (not created until approved): press A to approve",
		"a  S  sonnet  deps: -  $0.50-$1.50  planned",
		"b  M  opus  deps: a  $1.00-$3.00  planned",
		"total estimate: $1.50-$4.50",
	} {
		if !strings.Contains(v, want) {
			t.Errorf("view lacks %q:\n%s", want, v)
		}
	}
}

func TestPlannedTasksCursorMovesOverPlannedRows(t *testing.T) {
	t.Parallel()
	m, _, _, _ := tptModel(t, tptTasks)
	press(m, "tab") // focus the Tasks pane
	press(m, "down")
	if !strings.Contains(screen(m), "> b  M") {
		t.Errorf("cursor not on b after down:\n%s", screen(m))
	}
}

func TestPlannedTasksReadErrorShownInPane(t *testing.T) {
	t.Parallel()
	m, _, _, _ := tptModel(t, func(store.Goal) ([]planview.Task, error) { return nil, errors.New("plan is broken") })
	if v := screen(m); !strings.Contains(v, "plan is broken") {
		t.Errorf("view lacks the read error:\n%s", v)
	}
}

func TestPlannedTasksReadAgainOnlyWhenPlanChanges(t *testing.T) {
	t.Parallel()
	m, s, g, calls := tptModel(t, tptTasks)
	if got := calls.Load(); got != 1 {
		t.Fatalf("Planned calls after selecting = %d, want 1", got)
	}
	asyncTick(m, clock.Add(time.Second))
	asyncTick(m, clock.Add(2*time.Second))
	if got := calls.Load(); got != 1 {
		t.Errorf("Planned calls after ticks = %d, want 1", got)
	}
	if err := s.UpdateGoalPlan(context.Background(), g.ID, tptPlan(t, "a", "b")); err != nil {
		t.Fatal(err)
	}
	asyncTick(m, clock.Add(3*time.Second))
	if got := calls.Load(); got != 2 {
		t.Errorf("Planned calls after the plan changed = %d, want 2", got)
	}
}

func TestPlannedTasksLeavesApprovedGoalTasksPane(t *testing.T) {
	t.Parallel()
	s := seed(t)
	var calls atomic.Int32
	m, _ := newModel(t, s)
	m.opts.Planned = func(context.Context, store.Goal) ([]planview.Task, error) {
		calls.Add(1)
		return tptTasks(store.Goal{})
	}
	m.tasks.read = m.opts.Planned
	asyncTick(m, clock.Add(time.Second))
	v := screen(m)
	if strings.Contains(v, "not created until approved") {
		t.Errorf("approved goal shows planned tasks:\n%s", v)
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("Planned called %d times for an approved goal, want 0", got)
	}
}
