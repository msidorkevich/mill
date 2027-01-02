package cli

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

func TestRunWatchedGoalsListsUnlandedGoalsWithReadyTasks(t *testing.T) {
	t.Parallel()
	root, _ := waSetupTwoGoals(t)
	ctx := context.Background()
	id, err := project.RepoIdentity(ctx, root, "origin")
	if err != nil {
		t.Fatal(err)
	}
	// g4: approved, its task verified (queued to publish once approved); g5: a draft.
	if r := run(t, root, nil, "plan", "--file", writePlan(t, waSecondPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g4"); r.code != ExitOK {
		t.Fatalf("approve g4: %+v", r)
	}
	if r := run(t, root, nil, "plan", "--file", writePlan(t, waSecondPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	s := waRepoStore(t, root, id.Root)
	waVerify(t, s, "g4/a")
	// g3 has landed.
	if err := s.SetGoalStatus(ctx, "g3", store.GoalLanded, ""); err != nil {
		t.Fatal(err)
	}
	// A goal of another repository in the same store, with a verified task.
	other := waRepoStore(t, root, t.TempDir())
	g, err := other.CreateGoal(ctx, "Other", nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.Parse([]byte(rwPlan))
	if err != nil {
		t.Fatal(err)
	}
	if err := other.ApproveGoal(ctx, g.ID, p); err != nil {
		t.Fatal(err)
	}
	waVerify(t, other, g.ID+"/a")

	goals, err := watchedGoals(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, g := range goals {
		ids = append(ids, g.ID)
	}
	if want := []string{"g2", "g4"}; !slices.Equal(ids, want) {
		t.Errorf("watched goals = %v, want %v (g1 pending, g3 landed, g5 draft, %s another repository's)", ids, want, g.ID)
	}
}

func TestWatchedGoalsCountKeeperWorkButNotTheAgentsOfAnAttempt(t *testing.T) {
	t.Parallel()
	root, _ := waSetupTwoGoals(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	watched := func() []string {
		t.Helper()
		var out []string
		for name, list := range map[string]func(context.Context, *store.Store) ([]store.Goal, error){
			"keep": watchedGoals, "run": runWatchedGoals,
		} {
			goals, err := list(ctx, s)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, g := range goals {
				ids = append(ids, g.ID)
			}
			if out != nil && !slices.Equal(ids, out) {
				t.Fatalf("watched goals of %s = %v, of the other = %v", name, ids, out)
			}
			out = ids
		}
		return out
	}
	queue := func(kind, task string) {
		t.Helper()
		if _, _, err := s.QueueCommand(ctx, store.QueueSpec{Kind: kind, TaskID: task, Reason: "test"}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	// g1 is approved and not run: an attempt of it queues an agent command.
	queue(store.CommandAgent, "g1/a")
	if got, want := watched(), []string{"g2", "g3"}; !slices.Equal(got, want) {
		t.Errorf("watched goals with an attempt's agent queued on g1 = %v, want %v", got, want)
	}
	queue(store.CommandCIFix, "g1/b")
	if got, want := watched(), []string{"g1", "g2", "g3"}; !slices.Equal(got, want) {
		t.Errorf("watched goals with keeper work queued on g1 = %v, want %v", got, want)
	}
}

func TestRunWatchRecordStopsWhenLanded(t *testing.T) {
	t.Parallel()
	root, bare := rwRepo(t, "")
	hung := runwHung(t) // only a hung watch gets this far
	waits := 0
	wait := func(ctx context.Context, d time.Duration) bool {
		waits++
		if waits == 1 {
			w := cwrGoalRecord(t, root)
			if w.Command != "run" || w.GoalID != "g2" || !slices.Contains(w.Actions, "checked merges") ||
				!w.NextPassAt.Equal(w.PassEndedAt.Add(time.Minute)) {
				t.Errorf("watch during the wait = %+v, want a finished pass of run's watch of g2", w)
			}
			mergeReview(t, forge(t, bare), "g2/a")
		}
		if hung() {
			t.Error("the run kept watching after the review branch was merged")
			return false
		}
		return rwSleep(ctx)
	}
	r := cwrRun(t, context.Background(), root, wait, cwrNewClock().now, "run", "g2")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Landed: g2") {
		t.Fatalf("run: %+v", r)
	}
	w := cwrGoalRecord(t, root)
	if w.Command != "run" || w.GoalID != "g2" || w.StopReason != "landed" || w.StoppedAt.IsZero() ||
		!w.NextPassAt.IsZero() || w.PassEndedAt.IsZero() {
		t.Errorf("watch = %+v, want run's watch of g2 stopped as landed", w)
	}
}
