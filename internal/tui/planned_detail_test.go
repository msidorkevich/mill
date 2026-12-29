package tui

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/planview"
	"github.com/msidorkevich/mill/internal/store"
)

func tpdTasks(store.Goal) ([]planview.Task, error) {
	return []planview.Task{{
		ID: "a", Title: "Build the thing", Kind: "implement", Size: "S", Complexity: "low",
		Model: "sonnet", ModelWhy: "cheap and enough", Spec: "Do the first part.\nThen the second.",
		Acceptance: []string{"it builds"}, Owns: []string{"internal/a/**"}, Checks: []string{"go test ./internal/a"},
		CostLowUSD: tptF(0.5), CostHighUSD: tptF(1.5),
	}, {ID: "b", Size: "M", Model: "opus", DependsOn: []string{"a"}}}, nil
}

func tpdOpen(t *testing.T) *Model {
	t.Helper()
	m, _, _, _ := tptModel(t, tpdTasks)
	press(m, "tab", "enter")
	return m
}

func TestPlannedDetailShowsSpecOwnsChecksAndAcceptance(t *testing.T) {
	t.Parallel()
	v := screen(tpdOpen(t))
	for _, want := range []string{"Task detail", "Do the first part.", "Then the second.", "it builds", "internal/a/**", "go test ./internal/a", "Build the thing", "cheap and enough"} {
		if !strings.Contains(v, want) {
			t.Errorf("detail lacks %q:\n%s", want, v)
		}
	}
}

func TestPlannedDetailMarksTaskPlannedWithModelAndEstimate(t *testing.T) {
	t.Parallel()
	v := screen(tpdOpen(t))
	for _, want := range []string{"planned (not created)", "model: sonnet", "estimate: $0.50-$1.50", "kind: implement", "size: S", "complexity: low"} {
		if !strings.Contains(v, want) {
			t.Errorf("detail lacks %q:\n%s", want, v)
		}
	}
}

func TestPlannedDetailEscReturnsToTaskList(t *testing.T) {
	t.Parallel()
	m := tpdOpen(t)
	if cmd := press(m, "esc"); cmd != nil {
		m.Update(cmd())
	}
	v := screen(m)
	if strings.Contains(v, "planned (not created)  ") || !strings.Contains(v, "total estimate: $") {
		t.Errorf("esc did not return to the task list:\n%s", v)
	}
}

func TestPlannedDetailActionsSayToApproveThePlan(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"a", "c", "x", "r", "b", "o", "l"} {
		m, _, _, _ := tptModel(t, tpdTasks)
		press(m, "tab", key)
		if v := screen(m); !strings.Contains(v, "only planned") || !strings.Contains(v, "approve the plan with A") {
			t.Errorf("key %s in the list: no planned refusal:\n%s", key, v)
		}
		m = tpdOpen(t)
		press(m, key)
		if v := screen(m); !strings.Contains(v, "only planned") || !strings.Contains(v, "approve the plan with A") {
			t.Errorf("key %s in the detail: no planned refusal:\n%s", key, v)
		}
		if !strings.Contains(screen(m), "planned (not created)") {
			t.Errorf("key %s closed the detail", key)
		}
	}
}
