package cli

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

func TestRunDroppedGoalWhileWaitingStopsHoldingTheRunUp(t *testing.T) {
	t.Parallel()
	root, _, _ := blockedUpRepo(t, "")
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	out, done, end := blockedUpStart(t, ctx, root, true)
	testenv.EventuallyUntil(t, "the run says it waits for the operator", func() bool {
		return strings.Contains(out.String(), blockedUpWaitLine)
	}, end)
	s := openTestStore(t, root)
	if _, err := s.DropGoal(context.Background(), "g2", "not wanted"); err != nil {
		t.Fatal(err)
	}
	r := testenv.Receive(t, "the run's end after its goal was dropped", done)
	if r.code == ExitError {
		t.Fatalf("run: %+v", r)
	}
	if n := strings.Count(r.stdout, blockedUpWaitLine); n != 1 {
		t.Errorf("the waiting line is printed %d times, want once:\n%s", n, r.stdout)
	}
	if rwLockHeld(t, root) {
		t.Error("the run lock is still held after the run ended")
	}
}

// TestRunOfAGoalEndsWhileAnotherGoalIsDropped runs g1 to its end, with watching after the run
// enabled, while g2, whose only task blocked, was dropped before the run began.
func TestRunOfAGoalEndsWhileAnotherGoalIsDropped(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"run", "g1"}, {"run"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			script := `{"tasks": {
  "g1/a": ` + taskSteps(`{"a.txt": "a\n"}`) + `,
  "g1/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `,
  "g1/c": ` + taskSteps(`{"c.txt": "c\n"}`) + `,
  "g2/a": ` + taskSteps(`{"w.txt": "w\n"}`) + `
}}`
			root := goalRepo(t, script, "")
			plan := strings.Replace(rwPlan, `"test -f w.txt"`, `"false"`, 1)
			if r := run(t, root, nil, "plan", "--file", writePlan(t, plan)); r.code != ExitOK {
				t.Fatalf("plan: %+v", r)
			}
			if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
				t.Fatalf("approve plan: %+v", r)
			}
			// g2 runs and blocks: its check never passes.
			if r := rwRun(t, testenv.HangContext(t), root, nil, "run", "g2", "--no-watch"); r.code != ExitNotVerified {
				t.Fatalf("run g2 = %d, want %d: %+v", r.code, ExitNotVerified, r)
			}
			s := openTestStore(t, root)
			if g, err := s.GetGoal(context.Background(), "g2"); err != nil || g.Status != store.GoalBlocked {
				t.Fatalf("goal g2 = %+v, err = %v, want blocked", g, err)
			}
			if _, err := s.DropGoal(context.Background(), "g2", "not wanted"); err != nil {
				t.Fatal(err)
			}
			wait := func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }
			done := make(chan result, 1)
			go func() { done <- rwRun(t, testenv.HangContext(t), root, wait, args...) }()
			r := testenv.Receive(t, "the run's end", done)
			if r.code != ExitOK {
				t.Fatalf("run = %d, want %d: %+v", r.code, ExitOK, r)
			}
			for _, bad := range []string{"waiting for the operator", "Goal g2 is blocked", "Watching g2"} {
				if strings.Contains(r.stdout, bad) {
					t.Errorf("output holds %q for the dropped goal:\n%s", bad, r.stdout)
				}
			}
			if rwLockHeld(t, root) {
				t.Error("the run lock is still held after the run ended")
			}
		})
	}
}

func TestRunDroppedGoalIsNotListedAsBlockedNorWatched(t *testing.T) {
	t.Parallel()
	root, _, _ := blockedUpRepo(t, "")
	s := needsClearBlock(t, root, nil)
	ctx := context.Background()
	got, err := operatorBlockedGoals(ctx, s, []string{"g2"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"g2"}; !slices.Equal(got, want) {
		t.Fatalf("goal with a blocked task: blocked goals = %q, want %q", got, want)
	}
	if _, err := s.DropGoal(ctx, "g2", "not wanted"); err != nil {
		t.Fatal(err)
	}
	if got, err = operatorBlockedGoals(ctx, s, []string{"g2"}); err != nil || len(got) != 0 {
		t.Errorf("dropped goal: blocked goals = %q, err = %v, want none", got, err)
	}
	if goals, err := runWatchedGoals(ctx, s); err != nil || len(goals) != 0 {
		t.Errorf("dropped goal: watched goals = %v, err = %v, want none", goals, err)
	}
}

func TestRunGoalWithOnlyDroppedTasksIsNotListedAsBlocked(t *testing.T) {
	t.Parallel()
	root, _, _ := blockedUpRepo(t, "")
	// g2 runs and blocks: its check passes only once the gate file exists.
	_, done, _ := blockedUpStart(t, testenv.HangContext(t), root, false)
	if r := testenv.Receive(t, "the run's end", done); r.code != ExitNotVerified {
		t.Fatalf("run = %d, want %d: %+v", r.code, ExitNotVerified, r)
	}
	s := openTestStore(t, root)
	ctx := context.Background()
	if err := s.DropTask(ctx, "g2/a", "not wanted"); err != nil {
		t.Fatal(err)
	}
	got, err := operatorBlockedGoals(ctx, s, []string{"g2"})
	if err != nil || len(got) != 0 {
		t.Errorf("blocked goals = %q, err = %v, want none", got, err)
	}
}
