package tui

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// budgetReason is the block reason of a task its task budget blocks.
const budgetReason = "task budget cannot cover another attempt: spent 0 tok, $0.40 of $0.50, an attempt may use $1.00; run `mill task grant g1/b` or press b on it in the dashboard to grant one more attempt"

// The clear conditions of a task blocked by its task budget, by its goal budget and for
// another cause.
var (
	taskBudgetClear = store.BlockClear{Kind: store.ClearBudget, Ref: "g1/b"}
	goalBudgetClear = store.BlockClear{Kind: store.ClearBudget, Ref: "g1"}
	operatorClear   = store.BlockClear{Kind: store.ClearOperator}
)

// grantRig is actModel over actStore with g1/b blocked by reason, which clear clears.
func grantRig(t *testing.T, reason string, clear store.BlockClear) *actRig {
	t.Helper()
	s := actStore(t)
	if err := s.BlockWithClear(context.Background(), "g1/b", reason, clear); err != nil {
		t.Fatal(err)
	}
	return actModel(t, s)
}

func TestGrantKeyRunsTaskGrantOnBudgetBlockedTask(t *testing.T) {
	t.Parallel()
	for _, pane := range []string{"tasks", "needs"} {
		t.Run(pane, func(t *testing.T) {
			r := grantRig(t, budgetReason, taskBudgetClear)
			if pane == "tasks" {
				actSelectTask(t, r, "g1/b")
			} else {
				actSelectItem(t, r, "g1/b")
			}
			drain(r.m, press(r.m, "b"))
			want := []string{"task", "grant", "g1/b"}
			if got := starts(r.f); len(got) != 1 || !slices.Equal(got[0], want) {
				t.Errorf("starts = %q, want [%q]", got, want)
			}
			if s := actStatus(r.m); s != "" {
				t.Errorf("status line = %q, want none", s)
			}
		})
	}
}

func TestGrantKeyRefusedOnTaskNotBudgetBlocked(t *testing.T) {
	t.Parallel()
	const notBudget = "✗ grant budget g1/b: task is blocked, but not by its task budget; retry it (r) or drop it"
	for _, tc := range []struct {
		task, reason string
		clear        store.BlockClear
		want         string
	}{
		{"g1/b", "the gate failed", operatorClear, notBudget},
		{"g1/b", budgetReason, operatorClear, notBudget},
		{"g1/b", budgetReason, goalBudgetClear, notBudget},
		{"g1/v", "the gate failed", operatorClear, "✗ grant budget g1/v: task is verified; only a task its task budget blocks can be granted budget"},
	} {
		r := grantRig(t, tc.reason, tc.clear)
		actSelectTask(t, r, tc.task)
		drain(r.m, press(r.m, "b"))
		if got := starts(r.f); len(got) != 0 {
			t.Errorf("%s: starts = %q, want none", tc.task, got)
		}
		if s := actStatus(r.m); !strings.HasPrefix(s, tc.want) {
			t.Errorf("%s: status line = %q, want %q", tc.task, s, tc.want)
		}
	}
}

func TestGrantKeyLeavesGToTheGateLog(t *testing.T) {
	t.Parallel()
	r := grantRig(t, budgetReason, taskBudgetClear)
	actSelectTask(t, r, "g1/b")
	drain(r.m, press(r.m, "g"))
	if got := starts(r.f); len(got) != 0 {
		t.Errorf("g started %q, want nothing", got)
	}
	if s := actStatus(r.m); !strings.Contains(s, "gate log") || !strings.Contains(s, "combined check row") {
		t.Errorf("status line = %q, want the gate-log refusal", s)
	}
}

// grantDetailShow is `mill task show --json` of g1/b with status, reason and clear.
func grantDetailShow(t *testing.T, status, reason string, clear store.BlockClear) string {
	t.Helper()
	sp := spec("b")
	sp.ID = "g1/b"
	b, err := json.Marshal(map[string]any{"schema": "mill/task@1",
		"task": store.Task{Spec: sp, Status: status, Reason: reason, BlockClear: &clear, CreatedAt: clock, UpdatedAt: clock}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// grantDetail opens the task detail of g1/b, which task show reports with status, reason and clear.
func grantDetail(t *testing.T, status, reason string, clear store.BlockClear) *actRig {
	t.Helper()
	r := grantRig(t, reason, clear)
	r.f.Script(FakeResult{Stdout: grantDetailShow(t, status, reason, clear)}, "task", "show", "g1/b", "--json")
	r.f.Script(FakeResult{Stdout: reviewShowJSON(t, "g1/b")}, "review", "show", "g1/b", "--json")
	r.f.Script(FakeResult{Stdout: "+diff\n"}, "review", "show", "g1/b", "--diff")
	actSelectTask(t, r, "g1/b")
	drain(r.m, press(r.m, "enter"))
	if r.m.overlay != overlayDetail || r.m.detail.SelectedTask() != "g1/b" {
		t.Fatalf("enter did not open the detail of g1/b (overlay %d, task %q)", r.m.overlay, r.m.detail.SelectedTask())
	}
	return r
}

func TestGrantKeyInDetailHelpOnlyWhenBudgetBlocked(t *testing.T) {
	t.Parallel()
	r := grantDetail(t, store.TaskBlocked, "any wording", taskBudgetClear)
	if v := screen(r.m); !strings.Contains(v, "r retry  l log  b grant budget") {
		t.Fatalf("the key help of a budget-blocked task lacks the grant key:\n%s", v)
	}
	drain(r.m, press(r.m, "b"))
	want := []string{"task", "grant", "g1/b"}
	if got := starts(r.f); len(got) != 1 || !slices.Equal(got[0], want) {
		t.Errorf("starts = %q, want [%q]", got, want)
	}

	r = grantDetail(t, store.TaskBlocked, budgetReason, goalBudgetClear)
	if v := screen(r.m); strings.Contains(v, "grant budget") {
		t.Errorf("the key help of a task blocked by its goal budget shows the grant key:\n%s", v)
	}
	drain(r.m, press(r.m, "b"))
	if got := starts(r.f); len(got) != 0 {
		t.Errorf("b on a task blocked by its goal budget started %q", got)
	}
}
