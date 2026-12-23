package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func TestGoalDropDropsTasksAndGoal(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")

	r := run(t, root, nil, "goal", "drop", "g1", "-m", "why")
	if r.code != ExitOK || !strings.Contains(r.stdout, "dropped g1/a") || !strings.Contains(r.stdout, "goal g1 is dropped") {
		t.Fatalf("goal drop: %+v", r)
	}
	s := openTestStore(t, root)
	g, err := s.GetGoal(context.Background(), "g1")
	if err != nil || g.Status != store.GoalDropped {
		t.Fatalf("goal = %+v, %v; want dropped", g, err)
	}
	if st, _ := tdropStatus(t, root, "g1/a"); st != store.TaskDropped {
		t.Errorf("g1/a = %s, want dropped", st)
	}
}

func TestGoalDropRequiresWhy(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")

	r := run(t, root, nil, "goal", "drop", "g1")
	if r.code != ExitUsage || !strings.Contains(r.stderr, "-m is required") {
		t.Fatalf("goal drop without -m: %+v", r)
	}
	if st, _ := tdropStatus(t, root, "g1/a"); st != store.TaskPending {
		t.Errorf("g1/a = %s, want pending", st)
	}
}

func TestGoalDropRefusesGoalWithVerifiedTask(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	s := openTestStore(t, root)
	ctx := context.Background()
	for _, st := range []string{store.TaskRunning, store.TaskVerified} {
		if err := s.SetTaskStatus(ctx, "g1/a", st, "", ""); err != nil {
			t.Fatal(err)
		}
	}

	r := run(t, root, nil, "goal", "drop", "g1", "-m", "why")
	if r.code != ExitError || !strings.Contains(r.stderr, "g1/a") {
		t.Fatalf("goal drop: %+v", r)
	}
	if st, _ := tdropStatus(t, root, "g1/b"); st != store.TaskPending {
		t.Errorf("g1/b = %s, want pending (nothing changed)", st)
	}
	if g, _ := s.GetGoal(ctx, "g1"); g.Status == store.GoalDropped {
		t.Errorf("goal is dropped, want unchanged")
	}
}

func TestGoalHelpListsGoalDrop(t *testing.T) {
	t.Parallel()
	root := gitRepo(t)
	r := run(t, root, nil, "goal", "--help")
	if r.code != ExitOK || !strings.Contains(r.stdout, "mill goal drop") {
		t.Fatalf("goal --help: %+v", r)
	}
}
