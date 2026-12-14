package mergewatch

import (
	"context"
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// gldGoalDone marks goal done, as a run leaves it once every task has been worked.
func gldGoalDone(t *testing.T, o Options, goal string) {
	t.Helper()
	if err := o.Store.SetGoalStatus(context.Background(), goal, store.GoalDone, ""); err != nil {
		t.Fatal(err)
	}
}

func TestMergeCheckLandsGoalLeftDoneWithEveryTaskLanded(t *testing.T) {
	t.Parallel()
	o, _, g := goalFixture(t, "only")
	storetest.SetStatus(t, o.Store, g+"/only", store.TaskLanded)
	gldGoalDone(t, o, g)

	res, err := Check(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Landed) != 0 {
		t.Errorf("tasks landed = %v, want none", res.Landed)
	}
	if !reflect.DeepEqual(res.GoalsLanded, []string{g}) {
		t.Errorf("goals landed = %v, want [%s]", res.GoalsLanded, g)
	}
	if got := goalStatus(t, o, g); got != store.GoalLanded {
		t.Errorf("goal status = %s, want landed", got)
	}
	if n := goalLandedEvents(t, o, g); n != 1 {
		t.Errorf("goal-status landed events = %d, want 1", n)
	}
}

func TestMergeCheckLeavesGoalWithUnfinishedTaskUnlanded(t *testing.T) {
	t.Parallel()
	o, _, g := goalFixture(t, "done", "open")
	root := o.Paths.Root
	storetest.SetStatus(t, o.Store, g+"/done", store.TaskLanded)
	publishTask(t, o.Store, root, git(t, root, "rev-parse", "main"), g+"/open")
	gldGoalDone(t, o, g)

	res, err := Check(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Landed) != 0 || len(res.GoalsLanded) != 0 {
		t.Errorf("result = %+v, want no task and no goal landed", res)
	}
	if got := goalStatus(t, o, g); got != store.GoalDone {
		t.Errorf("goal status = %s, want done", got)
	}
	if n := goalLandedEvents(t, o, g); n != 0 {
		t.Errorf("goal-status landed events = %d, want none", n)
	}
}
