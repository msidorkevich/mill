package cli

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/notify"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// nrcMove claims task id with this test process and records phase as the step of its move.
func nrcMove(t *testing.T, root, id, phase string) {
	t.Helper()
	ctx := context.Background()
	s := openTestStore(t, root)
	c := store.Claimer{Owner: "needs-move-test", PID: os.Getpid(), Executable: os.Args[0]}
	if err := s.ClaimTasks(ctx, c, []string{id}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMovePhase(ctx, id, phase, ""); err != nil {
		t.Fatal(err)
	}
}

func TestNeedsMovingBlockedTaskShowsItsPhaseOnly(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	for _, id := range []string{"g1/a", "g1/b", "g1/c"} {
		setStatus(t, root, id, store.TaskBlocked)
	}
	nrcMove(t, root, "g1/a", "rebasing onto main")
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	if !strings.Contains(r.stdout, "g1     g1/a no PR yet — rebasing onto main\n") {
		t.Errorf("needs lacks the move phase of g1/a without a command:\n%s", r.stdout)
	}
	items, _, _ := strings.Cut(r.stdout, "\nRunning now:\n")
	if n := strings.Count(items, "g1/a"); n != 1 {
		t.Errorf("g1/a is listed %d times in the items, want once:\n%s", n, r.stdout)
	}
	if n := strings.Count(r.stdout, "fix the cause and retry"); n != 2 {
		t.Errorf("%d tasks to retry, want 2:\n%s", n, r.stdout)
	}
	if strings.Contains(r.stdout, "Nothing needs you") {
		t.Errorf("needs says nothing needs you with blocked tasks:\n%s", r.stdout)
	}
}

func TestNeedsRunCoversJoinedGoalAndAloneNeedsNothing(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	holdScopedRunLock(t, root, runlock.Scope{Goal: "g7", Joined: []string{"g1"}})
	want := fmt.Sprintf("Nothing needs you.\ng1     g1 — 3 tasks wait; the running mill run (pid %d) covers this goal\n", os.Getpid())
	for _, args := range [][]string{{"needs"}, {"needs", "--all"}} {
		r := run(t, root, nil, args...)
		got := r.stdout
		if len(args) > 1 {
			got = strings.Replace(got, "Repository "+needsStateRoot(t, root)+"\n", "", 1)
		}
		if r.code != ExitOK || got != want {
			t.Errorf("%v = %+v, want stdout %q", args, r, want)
		}
		if strings.Contains(r.stdout, "mill run g1") || strings.Contains(r.stdout, "->") {
			t.Errorf("%v prints a command:\n%s", args, r.stdout)
		}
	}
}

func TestNeedsRunCoversNoWatchAndStaleMergeAdviceForEveryGoal(t *testing.T) {
	t.Parallel()
	root := needsRepo(t) // g1/b is published, no watch, merges never checked
	holdScopedRunLock(t, root, runlock.Scope{Goal: "g7"})
	got := needsKinds(t, root, "g1")
	want := []string{needs.KindRunGoal, needs.KindApproveTask, needs.KindMerge}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("kinds = %v, want %v", got, want)
	}
}

func TestNeedsRunCoversIsLeftOutOfTheTUIAndOnEvent(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	holdScopedRunLock(t, root, runlock.Scope{})
	ctx := context.Background()
	s := openTestStore(t, root)

	items, err := tuiNeeds(s)(ctx)
	if err != nil || len(items) != 0 {
		t.Fatalf("TUI items = %+v, %v; want none", items, err)
	}

	cfg := config.Config{BaseBranch: "main", OnEvent: "true"}
	repo := needsStateRoot(t, root)
	opts := notify.Options{Needs: needs.Options{Base: "main", RunGoals: func(string) bool { return true }}}
	if err := notify.Deliver(ctx, s, cfg, repo, opts); err != nil {
		t.Fatal(err)
	}
	keys, started, err := s.ReportedNeeds(ctx, repo)
	if err != nil || !started || len(keys) != 0 {
		t.Fatalf("reported needs = %q (started %v), %v; want none", keys, started, err)
	}
}
