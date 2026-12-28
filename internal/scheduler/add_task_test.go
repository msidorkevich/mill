package scheduler

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

func addedTaskSpec(id string, deps ...string) taskspec.Spec {
	if deps == nil {
		deps = []string{}
	}
	return taskspec.Spec{ID: id, Title: id, Kind: "implement", Spec: "do " + id,
		Acceptance: []string{"works"}, Checks: []string{"go test ./x/"}, Owns: []string{id + ".go"}, Size: "S", DependsOn: deps}
}

// addedTaskGoal is newGoal with plan tasks that pass AddGoalTask's validation (a check each).
func addedTaskGoal(t *testing.T, ids ...string) (*store.Store, string) {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	p := plan.Plan{Goal: "goal", Assumptions: []string{}}
	for _, id := range ids {
		p.Tasks = append(p.Tasks, addedTaskSpec(id))
	}
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, p); err != nil {
		t.Fatal(err)
	}
	return s, g.ID
}

// addedTaskAwait polls until cond holds, failing at the deadline or at once when end, what
// makes cond true, has ended first.
func addedTaskAwait(t *testing.T, what string, cond func() bool, end testenv.End) {
	t.Helper()
	testenv.EventuallyUntil(t, what, cond, end)
}

func addedTaskIs(t *testing.T, s *store.Store, id, want string) func() bool {
	return func() bool {
		tk, err := s.GetTask(context.Background(), id)
		if err != nil {
			t.Errorf("GetTask %s: %v", id, err)
			return true
		}
		return tk.Status == want
	}
}

func addedTaskScheduler(s *store.Store, f *fake) *Scheduler {
	return &Scheduler{Store: s, MaxParallel: 3, RunTask: f.run, Sleep: pollSleep}
}

func addedTaskGoalStatus(t *testing.T, s *store.Store, g string) string {
	t.Helper()
	gl, err := s.GetGoal(context.Background(), g)
	if err != nil {
		t.Fatal(err)
	}
	return gl.Status
}

func TestRunningSchedulerStartsAddedTaskWithoutRestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := addedTaskGoal(t, "a", "b")
	a, b, c := g+"/a", g+"/b", g+"/c"
	f := newFake(s, a)
	ch, ended := swsRunAll(ctx, addedTaskScheduler(s, f), RunOptions{Goal: g, PollInterval: time.Millisecond})
	addedTaskAwait(t, "a and b to run", func() bool {
		return addedTaskIs(t, s, a, store.TaskRunning)() && addedTaskIs(t, s, b, store.TaskVerified)()
	}, ended)
	if _, err := s.AddGoalTask(ctx, g, addedTaskSpec("c"), "", plan.Toolchain{}); err != nil {
		t.Fatal(err)
	}
	addedTaskAwait(t, "c to verify while a is held", addedTaskIs(t, s, c, store.TaskVerified), ended)
	if got := status(t, s, a).Status; got != store.TaskRunning {
		t.Errorf("a = %s, want still running", got)
	}
	f.release[a] <- store.TaskVerified
	r := waitAll(t, ch)
	if len(r.res.Goals) != 1 || r.res.Goals[0].Status != store.GoalDone {
		t.Fatalf("result = %+v", r.res)
	}
	if f.index("start "+c) < 0 || f.index("end "+c) < 0 {
		t.Errorf("events = %v, want c to have run in this Run", f.events)
	}
	if got := status(t, s, c).Status; got != store.TaskVerified {
		t.Errorf("c = %s, want verified", got)
	}
	if got := addedTaskGoalStatus(t, s, g); got != store.GoalDone {
		t.Errorf("goal = %s, want done", got)
	}
}

func TestDoneGoalRunsAddedTaskAndEndsDone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := addedTaskGoal(t, "a")
	storetest.SetStatus(t, s, g+"/a", store.TaskVerified)
	if err := s.SetGoalStatus(ctx, g, store.GoalDone, ""); err != nil {
		t.Fatal(err)
	}
	sch := addedTaskScheduler(s, newFake(s))
	if err := sch.checkGoal(ctx, g); err == nil {
		t.Fatal("checkGoal accepted a done goal with nothing to run")
	}
	if _, err := s.AddGoalTask(ctx, g, addedTaskSpec("c"), "", plan.Toolchain{}); err != nil {
		t.Fatal(err)
	}
	if err := sch.checkGoal(ctx, g); err != nil {
		t.Fatalf("checkGoal after add: %v", err)
	}
	r := waitAll(t, runAll(ctx, sch, RunOptions{Goal: g, PollInterval: time.Millisecond}))
	if len(r.res.Goals) != 1 || r.res.Goals[0].Status != store.GoalDone {
		t.Fatalf("result = %+v", r.res)
	}
	if got := status(t, s, g+"/c").Status; got != store.TaskVerified {
		t.Errorf("c = %s", got)
	}
	if got := addedTaskGoalStatus(t, s, g); got != store.GoalDone {
		t.Errorf("goal = %s, want done", got)
	}
}

func TestAddedTaskWaitsForRunningDependency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := addedTaskGoal(t, "a")
	a, c := g+"/a", g+"/c"
	f := newFake(s, a)
	ch, ended := swsRunAll(ctx, addedTaskScheduler(s, f), RunOptions{Goal: g, PollInterval: time.Millisecond})
	addedTaskAwait(t, "a to run", addedTaskIs(t, s, a, store.TaskRunning), ended)
	if _, err := s.AddGoalTask(ctx, g, addedTaskSpec("c", "a"), "", plan.Toolchain{}); err != nil {
		t.Fatal(err)
	}
	// c must not start before a ends; the event order below proves it.
	f.release[a] <- store.TaskVerified
	r := waitAll(t, ch)
	if len(r.res.Goals) != 1 || r.res.Goals[0].Status != store.GoalDone {
		t.Fatalf("result = %+v", r.res)
	}
	if got := status(t, s, c).Status; got != store.TaskVerified {
		t.Fatalf("c = %s", got)
	}
	if f.index("end "+a) > f.index("start "+c) || f.index("start "+c) < 0 {
		t.Errorf("events = %v, want c to start after a ended", f.events)
	}
}
