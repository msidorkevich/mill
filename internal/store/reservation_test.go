package store

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// reserveOpen opens the database at path, with the claims of the pids in dead judged dead.
func reserveOpen(t *testing.T, path string, dead ...int) *Store {
	t.Helper()
	s, err := Open(context.Background(), path, Options{ClaimAlive: func(c TaskClaim) (bool, error) {
		for _, pid := range dead {
			if c.PID == pid {
				return false, nil
			}
		}
		return true, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// reserveGoal approves goal g1 with n tasks, g1/t0 and on.
func reserveGoal(t *testing.T, s *Store, n int) {
	t.Helper()
	ctx := context.Background()
	var tasks []taskspec.Spec
	for i := range n {
		tasks = append(tasks, spec(fmt.Sprintf("t%d", i)))
	}
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, plan.Plan{Goal: "goal", Assumptions: []string{}, Tasks: tasks}); err != nil {
		t.Fatal(err)
	}
}

// reserveStart is attempt 1 of task id, which may use 2 USD of a goal budget of 5.
func reserveStart(id string) BudgetStart {
	return BudgetStart{TaskID: id, N: 1, Role: RoleImplementer, Origin: OriginRun,
		Limits: budget.Limits{USD: 2}, Need: budget.Limits{USD: 2}, Goal: budget.Limits{USD: 5}, Count: budget.CountBillable}
}

// reserveWant starts b and fails unless the decision is want.
func reserveWant(t *testing.T, s *Store, b BudgetStart, want BudgetVerdict) BudgetDecision {
	t.Helper()
	d, err := s.StartAttemptInBudget(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	if d.Verdict != want || (d.AttemptID != 0) != (want == BudgetFits) {
		t.Fatalf("start %s = %+v, want %s", b.TaskID, d, want)
	}
	return d
}

func TestBudgetReservationLetsOnlyCoveredAttemptsStartAtOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		goal float64
		want int
	}{{2, 1}, {5, 2}} {
		path := filepath.Join(t.TempDir(), "mill.db")
		stores := []*Store{reserveOpen(t, path), reserveOpen(t, path)}
		const n = 8
		reserveGoal(t, stores[0], n)
		var wg sync.WaitGroup
		got := make([]BudgetDecision, n)
		errs := make([]error, n)
		begin := make(chan struct{})
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-begin
				b := reserveStart(fmt.Sprintf("g1/t%d", i))
				b.Goal.USD = tc.goal
				got[i], errs[i] = stores[i%2].StartAttemptInBudget(context.Background(), b)
			}()
		}
		close(begin)
		wg.Wait()
		started := 0
		for i := range n {
			if errs[i] != nil {
				t.Fatal(errs[i])
			}
			if got[i].Verdict == BudgetFits {
				started++
			} else if got[i].Verdict != BudgetWait || got[i].Goal != "g1" || got[i].Reserved.USD != 2*float64(tc.want) {
				t.Errorf("decision = %+v, want a wait for what %d attempt(s) reserve", got[i], tc.want)
			}
		}
		running, err := stores[0].RunningAttempts(context.Background())
		if err != nil || started != tc.want || len(running) != tc.want {
			t.Errorf("goal %v: %d started, %d running, %v; want %d", tc.goal, started, len(running), err, tc.want)
		}
	}
}

func TestBudgetReservationEndsWithTheAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := reserveOpen(t, filepath.Join(t.TempDir(), "mill.db"))
	reserveGoal(t, s, 5)
	a := reserveWant(t, s, reserveStart("g1/t0"), BudgetFits)
	reserveWant(t, s, reserveStart("g1/t1"), BudgetFits)
	reserveWant(t, s, reserveStart("g1/t2"), BudgetWait)
	if err := s.FinishAttempt(ctx, a.AttemptID, "ok", budget.Usage{CostUSD: 1}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	reserveWant(t, s, reserveStart("g1/t2"), BudgetFits) // 1 spent, 2 reserved
	reserveWant(t, s, reserveStart("g1/t3"), BudgetWait)
	if _, _, err := s.RecoverInterrupted(ctx, nil); err != nil {
		t.Fatal(err)
	}
	reserveWant(t, s, reserveStart("g1/t3"), BudgetFits)
	reserveWant(t, s, reserveStart("g1/t4"), BudgetFits)
}

func TestBudgetReservationOfDeadClaimCountsNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := reserveOpen(t, filepath.Join(t.TempDir(), "mill.db"), 200)
	reserveGoal(t, s, 3)
	for i, pid := range []int{100, 200} {
		id := fmt.Sprintf("g1/t%d", i)
		if err := s.ClaimTasks(ctx, Claimer{Owner: id, PID: pid, Command: "run"}, []string{id}); err != nil {
			t.Fatal(err)
		}
	}
	b := reserveStart("g1/t2")
	dead := reserveStart("g1/t1")
	dead.Goal = budget.Limits{USD: 2}
	b.Goal = budget.Limits{USD: 2}
	reserveWant(t, s, dead, BudgetFits)
	// The dead attempt is not running here: too much need blocks instead of waiting.
	b.Need.USD = 3
	reserveWant(t, s, b, BudgetBlock)
	b.Need.USD = 2
	live := reserveStart("g1/t0")
	live.Goal = b.Goal
	a := reserveWant(t, s, live, BudgetFits)
	reserveWant(t, s, b, BudgetWait)
	if err := s.FinishAttempt(ctx, a.AttemptID, "ok", budget.Usage{}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	reserveWant(t, s, b, BudgetFits)
}

func TestBudgetReservationDoesNotCountRecordedUsageTwice(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := reserveOpen(t, filepath.Join(t.TempDir(), "mill.db"))
	reserveGoal(t, s, 3)
	b := reserveStart("g1/t0")
	b.Limits.Tokens, b.Need.Tokens = 100, 100
	a := reserveWant(t, s, b, BudgetFits)
	use := func(u budget.Usage) {
		t.Helper()
		if err := s.UpdateAttemptUsage(ctx, a.AttemptID, u, true); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want BudgetVerdict, usd float64, tokens int64) {
		t.Helper()
		c := reserveStart("g1/t1")
		c.Goal = budget.Limits{USD: 4, Tokens: 200}
		c.Need.Tokens = 100
		d, err := s.CheckBudget(ctx, c)
		if err != nil || d.Verdict != want || d.Reserved != (budget.Limits{USD: usd, Tokens: tokens}) {
			t.Fatalf("decision = %+v, %v; want %s with %v and %d tokens reserved", d, err, want, usd, tokens)
		}
	}
	check(BudgetFits, 2, 100)
	use(budget.Usage{InputTokens: 50, OutputTokens: 10, CacheReadTokens: 1000, CostUSD: 1.5})
	check(BudgetFits, 0.5, 40)
	// Past its limit it reserves nothing more, and what it spent counts.
	use(budget.Usage{InputTokens: 120, CostUSD: 2.5})
	check(BudgetWait, 0, 0)

	// An interrupted run that starts over may use its whole limit again.
	use(budget.Usage{CostUSD: 1})
	if err := s.FinishAttempt(ctx, a.AttemptID, "cancelled", budget.Usage{CostUSD: 1}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	reserveWant(t, s, b, BudgetFits)
	check(BudgetWait, 2, 100)
}

func TestBudgetReservationOfAttemptStartedWithoutLimitsIsNothing(t *testing.T) {
	t.Parallel()
	s := reserveOpen(t, filepath.Join(t.TempDir(), "mill.db"))
	reserveGoal(t, s, 2)
	// As an attempt started by a mill without reservations.
	if _, err := s.StartAttempt(context.Background(), "g1/t0", 1, RoleImplementer); err != nil {
		t.Fatal(err)
	}
	b := reserveStart("g1/t1")
	b.Goal.USD = 1
	reserveWant(t, s, b, BudgetWait) // it runs, so the task does not block
	b.Goal.USD = 2
	reserveWant(t, s, b, BudgetFits)
}

func TestBudgetReservationInTaskBudget(t *testing.T) {
	t.Parallel()
	s := reserveOpen(t, filepath.Join(t.TempDir(), "mill.db"))
	reserveGoal(t, s, 2)
	b := reserveStart("g1/t0")
	b.Task.USD, b.Goal.USD = 3, 0
	reserveWant(t, s, b, BudgetFits)
	b.N = 2
	if d := reserveWant(t, s, b, BudgetWait); d.Goal != "" {
		t.Fatalf("decision = %+v, want the task budget's", d)
	}
	// Another task's attempts do not count against it.
	b.TaskID = "g1/t1"
	reserveWant(t, s, b, BudgetFits)
}
