package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
)

// grantStore opens a store with goal g1 of n tasks, g1/t0 and on.
func grantStore(t *testing.T, n int) *Store {
	t.Helper()
	s := reserveOpen(t, filepath.Join(t.TempDir(), "mill.db"))
	reserveGoal(t, s, n)
	return s
}

func grant(t *testing.T, s *Store, taskID string, l budget.Limits) {
	t.Helper()
	if err := s.GrantTaskBudget(context.Background(), taskID, l, "operator", OpOriginCLI); err != nil {
		t.Fatal(err)
	}
}

// checkWant checks b without starting it and fails unless the decision is want.
func checkWant(t *testing.T, s *Store, b BudgetStart, want BudgetVerdict) BudgetDecision {
	t.Helper()
	d, err := s.CheckBudget(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	if d.Verdict != want {
		t.Fatalf("check %s = %+v, want %s", b.TaskID, d, want)
	}
	return d
}

func TestTaskBudgetGrantsAddUp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := grantStore(t, 1)
	// The task budget of $1 cannot cover an attempt that may use $2.
	b := reserveStart("g1/t0")
	b.Task.USD = 1
	checkWant(t, s, b, BudgetBlock)
	grant(t, s, "g1/t0", budget.Limits{USD: 0.5})
	checkWant(t, s, b, BudgetBlock)
	grant(t, s, "g1/t0", budget.Limits{USD: 0.5, Tokens: 100})

	gs, err := s.TaskBudgetGrants(ctx, "g1/t0")
	if err != nil {
		t.Fatal(err)
	}
	if len(gs) != 2 || gs[0].Limits != (budget.Limits{USD: 0.5}) || gs[1].Limits != (budget.Limits{USD: 0.5, Tokens: 100}) ||
		gs[0].GrantedBy != "operator" || gs[0].Origin != OpOriginCLI || gs[0].TaskID != "g1/t0" || gs[0].CreatedAt.IsZero() {
		t.Fatalf("grants = %+v, want $0.50 and $0.50 / 100 tokens by operator from cli", gs)
	}
	total, err := s.TaskGrantTotal(ctx, s.DB(), "g1/t0")
	if err != nil {
		t.Fatal(err)
	}
	if total != (budget.Limits{USD: 1, Tokens: 100}) {
		t.Fatalf("grant total = %+v, want $1 and 100 tokens", total)
	}
	// $1 + $0.50 + $0.50 covers the $2 attempt.
	reserveWant(t, s, b, BudgetFits)
}

func TestTaskBudgetGrantLetsAttemptFitOnlyForThatTask(t *testing.T) {
	t.Parallel()
	s := grantStore(t, 2)
	b := reserveStart("g1/t0")
	b.Task.USD, b.Goal.USD = 1, 0
	other := b
	other.TaskID = "g1/t1"
	reserveWant(t, s, b, BudgetBlock)
	reserveWant(t, s, other, BudgetBlock)
	grant(t, s, "g1/t0", b.Limits)
	reserveWant(t, s, b, BudgetFits)
	// Another task's check is unchanged.
	if d := reserveWant(t, s, other, BudgetBlock); d.Goal != "" {
		t.Fatalf("decision = %+v, want the task budget's", d)
	}
}

func TestTaskBudgetGrantDoesNotRaiseUnlimitedUnit(t *testing.T) {
	t.Parallel()
	s := grantStore(t, 1)
	// No USD limit on the task: a grant in USD does not create one.
	b := reserveStart("g1/t0")
	b.Task, b.Goal = budget.Limits{}, budget.Limits{}
	b.Limits.USD, b.Need.USD = 50, 50
	grant(t, s, "g1/t0", budget.Limits{USD: 1})
	reserveWant(t, s, b, BudgetFits)
}

func TestTaskBudgetGrantDoesNotRaiseGoalBudget(t *testing.T) {
	t.Parallel()
	s := grantStore(t, 1)
	b := reserveStart("g1/t0")
	b.Task.USD, b.Goal.USD = 1, 1
	grant(t, s, "g1/t0", budget.Limits{USD: 5})
	if d := reserveWant(t, s, b, BudgetBlock); d.Goal != "g1" {
		t.Fatalf("decision = %+v, want the goal budget's block", d)
	}
}

func TestTaskBudgetGrantRecordsOperatorAction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := grantStore(t, 1)
	if err := s.GrantTaskBudget(ctx, "g1/t0", budget.Limits{USD: 2, Tokens: 300}, "operator", OpOriginDashboard); err != nil {
		t.Fatal(err)
	}
	evs := operatorActionEvents(t, s)
	if len(evs) != 1 || evs[0].GoalID != "g1" || evs[0].TaskID != "g1/t0" {
		t.Fatalf("operator-action events = %+v, want one of g1/t0", evs)
	}
	var d OperatorActionData
	if err := json.Unmarshal(evs[0].Data, &d); err != nil {
		t.Fatal(err)
	}
	want := OperatorActionData{Action: OpGrant, Origin: OpOriginDashboard, Task: "g1/t0", Detail: "$2.00 and 300 tokens"}
	if d != want {
		t.Fatalf("event data = %+v, want %+v", d, want)
	}
}

func TestTaskBudgetGrantRejectsBadInput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := grantStore(t, 1)
	for name, call := range map[string]func() error{
		"unknown task": func() error {
			return s.GrantTaskBudget(ctx, "g1/nope", budget.Limits{USD: 1}, "operator", OpOriginCLI)
		},
		"empty grant": func() error { return s.GrantTaskBudget(ctx, "g1/t0", budget.Limits{}, "operator", OpOriginCLI) },
		"negative":    func() error { return s.GrantTaskBudget(ctx, "g1/t0", budget.Limits{USD: -1}, "operator", OpOriginCLI) },
		"auto origin": func() error { return s.GrantTaskBudget(ctx, "g1/t0", budget.Limits{USD: 1}, "operator", OpOriginAuto) },
	} {
		if err := call(); err == nil {
			t.Errorf("%s: grant succeeded, want an error", name)
		} else if name == "unknown task" && !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: err = %v, want ErrNotFound", name, err)
		}
	}
	if gs, err := s.TaskBudgetGrants(ctx, "g1/t0"); err != nil || len(gs) != 0 {
		t.Fatalf("grants = %+v, %v; want none", gs, err)
	}
	if evs := operatorActionEvents(t, s); len(evs) != 0 {
		t.Fatalf("operator-action events = %+v, want none", evs)
	}
}
