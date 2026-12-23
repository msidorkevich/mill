package syncer

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// drpDrop blocks task id and drops it.
func drpDrop(t *testing.T, s *store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	if err := s.SetTaskStatus(ctx, id, store.TaskBlocked, "", "stuck"); err != nil {
		t.Fatal(err)
	}
	if err := s.DropTask(ctx, id, "not needed"); err != nil {
		t.Fatal(err)
	}
}

func TestGoalLandsWhenRemainingTaskIsDropped(t *testing.T) {
	t.Parallel()
	o := stackedGoal(t, false)
	ctx := context.Background()
	drpDrop(t, o.Store, "g1/b")
	git(t, o.Paths.Root, "push", "-q", "origin", "mill/g1/a:main")

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.GoalsLanded, []string{"g1"}) {
		t.Fatalf("goals landed = %v, want [g1]", res.GoalsLanded)
	}
	g, err := o.Store.GetGoal(ctx, "g1")
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != store.GoalLanded {
		t.Errorf("goal status = %s, want landed", g.Status)
	}
}

func TestDroppedTaskIsNotPublishedOrRestacked(t *testing.T) {
	t.Parallel()
	o := stackedGoal(t, false) // a moved, so b would be restacked
	ctx := context.Background()
	drpDrop(t, o.Store, "g1/b")
	before, err := o.Store.GetBranch(ctx, "g1/b")
	if err != nil {
		t.Fatal(err)
	}

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Restacked) != 0 || len(res.Republished) != 0 || len(res.Landed) != 0 || len(res.GoalsLanded) != 0 {
		t.Fatalf("result = %+v, want nothing done", res)
	}
	if head := git(t, o.Paths.Root, "rev-parse", "mill/g1/b"); head != before.HeadSHA {
		t.Errorf("b head = %s, want unchanged %s", head, before.HeadSHA)
	}
	if out := git(t, o.Paths.Root, "ls-remote", "--heads", "origin"); strings.Contains(out, "g1/b") {
		t.Errorf("b was pushed: %q", out)
	}
	tk, err := o.Store.GetTask(ctx, "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskDropped {
		t.Errorf("b status = %s, want dropped", tk.Status)
	}
}

func TestLandGoalLeavesDroppedGoalAlone(t *testing.T) {
	t.Parallel()
	o := stackedGoal(t, false)
	ctx := context.Background()
	if err := o.Store.SetGoalStatus(ctx, "g1", store.GoalDropped, "every task was dropped"); err != nil {
		t.Fatal(err)
	}
	landed, err := LandGoalIfFinished(ctx, o.Store, "g1")
	if err != nil {
		t.Fatal(err)
	}
	g, err := o.Store.GetGoal(ctx, "g1")
	if err != nil {
		t.Fatal(err)
	}
	if landed || g.Status != store.GoalDropped {
		t.Fatalf("landed = %v, status = %s, want false and dropped", landed, g.Status)
	}
}
