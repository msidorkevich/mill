package scheduler

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/sendback"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// sendBackTask sends task id back with one operator note, as `mill review changes` does.
func sendBackTask(t *testing.T, s *store.Store, id string) {
	t.Helper()
	res, err := sendback.Send(context.Background(), sendback.Options{Store: s, TaskID: id,
		Notes: []string{"handle the empty input"}, Origin: store.OpOriginCLI, Command: "review changes", Out: io.Discard})
	if err != nil || !res.Sent {
		t.Fatalf("send back %s: sent=%v err=%v", id, res.Sent, err)
	}
}

// verifiedAndFree reports whether task id is verified and the scheduler has released its claim
// on it, which it does a moment later: until then a send-back is refused because id is busy.
func verifiedAndFree(t *testing.T, s *store.Store, id string) bool {
	t.Helper()
	if !addedTaskIs(t, s, id, store.TaskVerified)() {
		return false
	}
	claims, err := s.ClaimedTasks(context.Background())
	if err != nil {
		t.Fatalf("ClaimedTasks: %v", err)
	}
	_, held := claims[id]
	return !held
}

// starts counts the runs of task id the fake recorded.
func (f *fake) starts(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, ev := range f.events {
		if ev == "start "+id {
			n++
		}
	}
	return n
}

func TestSchedulerPicksUpSentBackTaskOfItsGoal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := addedTaskGoal(t, "a", "b")
	a, b := g+"/a", g+"/b"
	f := newFake(s, b)
	ch, ended := swsRunAll(ctx, addedTaskScheduler(s, f), RunOptions{Goal: g, PollInterval: time.Millisecond})
	addedTaskAwait(t, "a verified while b is held", func() bool {
		return verifiedAndFree(t, s, a) && addedTaskIs(t, s, b, store.TaskRunning)()
	}, ended)
	sendBackTask(t, s, a)
	addedTaskAwait(t, "a to run again and verify", func() bool {
		return f.starts(a) == 2 && addedTaskIs(t, s, a, store.TaskVerified)()
	}, ended)
	f.release[b] <- store.TaskVerified
	r := waitAll(t, ch)
	if len(r.res.Goals) != 1 || r.res.Goals[0].Status != store.GoalDone {
		t.Fatalf("result = %+v", r.res)
	}
	if got := f.starts(a); got != 2 {
		t.Errorf("a started %d times in the run, want 2 (events %v)", got, f.events)
	}

	// A restarted scheduler has nothing left to run: the send-back is taken up once.
	waitAll(t, runAll(ctx, addedTaskScheduler(s, f), RunOptions{PollInterval: time.Millisecond}))
	if got := f.starts(a); got != 2 {
		t.Errorf("a started %d times after a restart, want still 2 (events %v)", got, f.events)
	}
	if got := status(t, s, a).Status; got != store.TaskVerified {
		t.Errorf("a = %s, want verified", got)
	}
}

func TestSchedulerPicksUpSentBackTaskInRunOfEveryGoal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := addedTaskGoal(t, "a", "b")
	a, b := g+"/a", g+"/b"
	f := newFake(s, b)
	ch, ended := swsRunAll(ctx, addedTaskScheduler(s, f), RunOptions{PollInterval: time.Millisecond})
	addedTaskAwait(t, "a verified while b is held", func() bool {
		return verifiedAndFree(t, s, a) && addedTaskIs(t, s, b, store.TaskRunning)()
	}, ended)
	sendBackTask(t, s, a)
	addedTaskAwait(t, "a to run again and verify", func() bool {
		return f.starts(a) == 2 && addedTaskIs(t, s, a, store.TaskVerified)()
	}, ended)
	f.release[b] <- store.TaskVerified
	waitAll(t, ch)
}

func TestSchedulerPicksUpSentBackTaskNotOfAnotherGoal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := addedTaskGoal(t, "a", "b")
	b := g + "/b"
	other, err := s.CreateGoal(ctx, "other", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, other.ID, plan.Plan{Goal: "other", Assumptions: []string{}, Tasks: []taskspec.Spec{addedTaskSpec("x")}}); err != nil {
		t.Fatal(err)
	}
	x := other.ID + "/x"
	storetest.SetStatus(t, s, x, store.TaskVerified)
	f := newFake(s, b)
	cs := &countingSleep{}
	sch := addedTaskScheduler(s, f)
	sch.Sleep = cs.sleep
	ch, ended := swsRunAll(ctx, sch, RunOptions{Goal: g, PollInterval: time.Millisecond})
	addedTaskAwait(t, "b to run", addedTaskIs(t, s, b, store.TaskRunning), ended)
	sendBackTask(t, s, x)
	cs.waitPolls(t, 2, ended) // it has read the store at least once since
	f.release[b] <- store.TaskVerified
	waitAll(t, ch)
	if got := f.starts(x); got != 0 {
		t.Errorf("x started %d times, want 0: a run of goal %s took a task of goal %s (events %v)", got, g, other.ID, f.events)
	}
	if got := status(t, s, x).Status; got != store.TaskPending {
		t.Errorf("x = %s, want pending for the next run", got)
	}
}

func TestSchedulerPicksUpSentBackTaskNotInRunOfAnotherTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := addedTaskGoal(t, "a", "b")
	a, b := g+"/a", g+"/b"
	storetest.SetStatus(t, s, a, store.TaskVerified)
	f := newFake(s, b)
	cs := &countingSleep{}
	sch := addedTaskScheduler(s, f)
	sch.Sleep = cs.sleep
	ch, ended := swsRunAll(ctx, sch, RunOptions{Task: b, PollInterval: time.Millisecond})
	addedTaskAwait(t, "b to run", addedTaskIs(t, s, b, store.TaskRunning), ended)
	sendBackTask(t, s, a)
	cs.waitPolls(t, 2, ended) // it has read the store at least once since
	f.release[b] <- store.TaskVerified
	waitAll(t, ch)
	if got := f.starts(a); got != 0 {
		t.Errorf("a started %d times, want 0 in a run of task %s only (events %v)", got, b, f.events)
	}
	if got := status(t, s, a).Status; got != store.TaskPending {
		t.Errorf("a = %s, want pending for the next run", got)
	}
}
