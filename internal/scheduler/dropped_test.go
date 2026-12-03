package scheduler

import (
	"context"
	"slices"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// drpRun drops the task "gone" of a goal that also has the task "kept", then runs the goal.
func drpRun(t *testing.T) (*store.Store, string, *fake, Result) {
	t.Helper()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "gone"}, task{id: "kept"})
	if err := s.DropTask(ctx, g+"/gone", "not needed"); err != nil {
		t.Fatal(err)
	}
	f := newFake(s)
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Sleep: pollSleep}
	r := wait(t, runAsync(ctx, sch, g, Options{}))
	if r.err != nil {
		t.Fatal(r.err)
	}
	return s, g, f, r.res
}

func TestSchedulerSkipsDroppedTask(t *testing.T) {
	t.Parallel()
	s, g, f, _ := drpRun(t)
	if want := []string{g + "/kept=pending"}; !slices.Equal(f.seen, want) {
		t.Errorf("ran %v, want %v", f.seen, want)
	}
	if got := status(t, s, g+"/gone").Status; got != store.TaskDropped {
		t.Errorf("gone status = %s, want dropped", got)
	}
}

func TestGoalWithDroppedTaskEndsDone(t *testing.T) {
	t.Parallel()
	s, g, _, res := drpRun(t)
	if res.Status != store.GoalDone || res.Reason != "" {
		t.Fatalf("result = %+v, want done", res)
	}
	got, err := s.GetGoal(context.Background(), g)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.GoalDone {
		t.Errorf("goal status = %s, want done", got.Status)
	}
	// Nothing is left to run, so the done goal is refused like any other.
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: newFake(s).run, Sleep: pollSleep}
	if r := wait(t, runAsync(context.Background(), sch, g, Options{})); r.err == nil {
		t.Errorf("run of the done goal = %+v, want it refused", r.res)
	}
}
