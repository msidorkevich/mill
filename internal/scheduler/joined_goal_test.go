package scheduler

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// joinedTaker is a TakeGoals that hands out the goals the test offers, each once, plus those
// planned for a given call (1 is the first), and counts its calls.
type joinedTaker struct {
	mu      sync.Mutex
	plan    map[int][]string
	offered []string
	err     error
	calls   int
	handed  int // goals handed to Run so far
}

func (j *joinedTaker) take(ctx context.Context) ([]string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.calls++
	if j.err != nil {
		return nil, j.err
	}
	out := append(j.plan[j.calls], j.offered...)
	j.offered = nil
	j.handed += len(out)
	return out, nil
}

func (j *joinedTaker) offer(goals ...string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.offered = append(j.offered, goals...)
}

func (j *joinedTaker) handedOut(n int) func() bool {
	return func() bool {
		j.mu.Lock()
		defer j.mu.Unlock()
		return j.handed >= n
	}
}

func (j *joinedTaker) callCount() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.calls
}

func joinedScheduler(s *store.Store, f *fake, maxParallel int, out *syncBuf) *Scheduler {
	clock := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	return &Scheduler{Store: s, MaxParallel: maxParallel, RunTask: f.run, Out: out,
		Now: func() time.Time { return clock }, Sleep: pollSleep}
}

func joinedGoals(r RunResult) []string {
	var ids []string
	for _, g := range r.Goals {
		ids = append(ids, g.GoalID)
	}
	return ids
}

func TestRunTakesJoinedGoalAndRunsItsTasksOneAtATime(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	g1 := addGoal(t, s, task{id: "a"})
	g2 := addGoal(t, s, task{id: "c"}, task{id: "d"})
	a, c, d := store.TaskID(g1, "a"), store.TaskID(g2, "c"), store.TaskID(g2, "d")
	f := newFake(s, a)
	out := &syncBuf{}
	// The first call (before the first poll) returns nothing; a later one returns g2.
	j := &joinedTaker{plan: map[int][]string{2: {g2}}}
	ch, ended := swsRunAll(context.Background(), joinedScheduler(s, f, 1, out),
		RunOptions{Goal: g1, TakeGoals: j.take, PollInterval: time.Millisecond})

	if got := f.waitStartUntil(t, ended); got != a {
		t.Fatalf("first start = %s, want %s", got, a)
	}
	if got := status(t, s, c).Status; got != store.TaskPending {
		t.Errorf("c = %s before g2 was taken, want pending", got)
	}
	f.release[a] <- store.TaskVerified
	r := waitAll(t, ch)

	if !strings.Contains(out.String(), "goal "+g2+": taken into this run\n") {
		t.Errorf("log = %q, want g2 taken into the run", out.String())
	}

	if f.maxActive != 1 || len(f.overlaps) != 0 {
		t.Fatalf("max concurrent = %d, overlaps %v; want one task at a time across both goals", f.maxActive, f.overlaps)
	}
	for _, id := range []string{a, c, d} {
		if got := status(t, s, id).Status; got != store.TaskVerified {
			t.Errorf("%s = %s, want verified", id, got)
		}
	}
	if got := joinedGoals(r.res); !slices.Equal(got, []string{g1, g2}) {
		t.Fatalf("result goals = %v, want [%s %s]", got, g1, g2)
	}
	for _, g := range []string{g1, g2} {
		if resultOf(r.res, g).Status != store.GoalDone || goalStatus(t, s, g).Status != store.GoalDone {
			t.Errorf("goal %s: result %+v, store %s; want done", g, resultOf(r.res, g), goalStatus(t, s, g).Status)
		}
	}
}

func TestRunWaitsForJoinedGoalAfterItsOwnGoalEnds(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	g1 := addGoal(t, s, task{id: "a"})
	g2 := addGoal(t, s, task{id: "c"})
	a, c := store.TaskID(g1, "a"), store.TaskID(g2, "c")
	f := newFake(s, a, c)
	j := &joinedTaker{}
	ch, ended := swsRunAll(context.Background(), joinedScheduler(s, f, 2, &syncBuf{}),
		RunOptions{Goal: g1, TakeGoals: j.take, PollInterval: time.Millisecond})

	if got := f.waitStartUntil(t, ended); got != a {
		t.Fatalf("first start = %s, want %s", got, a)
	}
	j.offer(g2)
	if got := f.waitStartUntil(t, ended); got != c {
		t.Fatalf("second start = %s, want %s", got, c)
	}
	f.release[a] <- store.TaskVerified
	addedTaskAwait(t, "g1 to end", func() bool { return goalStatus(t, s, g1).Status == store.GoalDone }, ended)
	select {
	case r := <-ch:
		t.Fatalf("Run returned %+v (err %v) while %s still runs", r.res, r.err, c)
	default:
	}
	if got := goalStatus(t, s, g2).Status; got != store.GoalRunning {
		t.Errorf("g2 = %s while c runs, want running", got)
	}
	f.release[c] <- store.TaskVerified
	r := waitAll(t, ch)
	if got := joinedGoals(r.res); !slices.Equal(got, []string{g1, g2}) {
		t.Fatalf("result goals = %v, want [%s %s]", got, g1, g2)
	}
	if got := resultOf(r.res, g2).Status; got != store.GoalDone {
		t.Errorf("g2 result = %s, want done", got)
	}
	if got := status(t, s, c).Status; got != store.TaskVerified {
		t.Errorf("c = %s, want verified", got)
	}
}

func TestRunSkipsJoinedGoalThatCannotRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	g1 := addGoal(t, s, task{id: "a"})
	draft, err := s.CreateGoal(ctx, "draft goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	a := store.TaskID(g1, "a")
	f := newFake(s, a)
	out := &syncBuf{}
	j := &joinedTaker{}
	ch, ended := swsRunAll(ctx, joinedScheduler(s, f, 2, out),
		RunOptions{Goal: g1, TakeGoals: j.take, PollInterval: time.Millisecond})

	f.waitStartUntil(t, ended)
	j.offer(draft.ID)
	addedTaskAwait(t, "the draft to be offered", j.handedOut(1), ended)
	f.release[a] <- store.TaskVerified
	r := waitAll(t, ch)

	want := "goal " + draft.ID + ": not taken into this run: " + CheckGoal(ctx, s, draft.ID).Error() + "\n"
	if !strings.Contains(out.String(), want) {
		t.Errorf("log = %q, want line %q", out.String(), want)
	}
	if strings.Contains(out.String(), "goal "+draft.ID+": taken into this run") {
		t.Errorf("log = %q, want the draft not taken", out.String())
	}
	if got := joinedGoals(r.res); !slices.Equal(got, []string{g1}) {
		t.Fatalf("result goals = %v, want only %s", got, g1)
	}
	if got := goalStatus(t, s, draft.ID).Status; got != store.GoalDraft {
		t.Errorf("draft goal = %s, want still draft", got)
	}
}

func TestRunOfEveryGoalNeverTakesJoinedGoals(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	g1 := addGoal(t, s, task{id: "a"})
	f := newFake(s)
	j := &joinedTaker{}
	r := waitAll(t, runAll(context.Background(), joinedScheduler(s, f, 1, &syncBuf{}),
		RunOptions{TakeGoals: j.take, PollInterval: time.Millisecond}))
	if n := j.callCount(); n != 0 {
		t.Fatalf("TakeGoals called %d times in a run of every goal", n)
	}
	if resultOf(r.res, g1).Status != store.GoalDone {
		t.Fatalf("Run = %+v", r.res)
	}
}

func TestRunEndsWhenTakingJoinedGoalsFails(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	g1 := addGoal(t, s, task{id: "a"})
	f := newFake(s)
	j := &joinedTaker{err: errors.New("read joins: disk gone")}
	r := <-runAll(context.Background(), joinedScheduler(s, f, 1, &syncBuf{}),
		RunOptions{Goal: g1, TakeGoals: j.take, PollInterval: time.Millisecond})
	if r.err == nil || !strings.Contains(r.err.Error(), "disk gone") {
		t.Fatalf("Run err = %v, want the TakeGoals error", r.err)
	}
	if f.index("start "+store.TaskID(g1, "a")) >= 0 {
		t.Errorf("a started after TakeGoals failed: %v", f.events)
	}
}

func TestRunCoversJoinedGoalsGivenAtStart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	g1 := addGoal(t, s, task{id: "a"})
	g2 := addGoal(t, s, task{id: "c"})
	g3 := addGoal(t, s, task{id: "e"})
	f := newFake(s)
	r := waitAll(t, runAll(ctx, joinedScheduler(s, f, 2, &syncBuf{}),
		RunOptions{Goal: g1, Goals: []string{g2}, PollInterval: time.Millisecond}))
	if got := joinedGoals(r.res); !slices.Equal(got, []string{g1, g2}) {
		t.Fatalf("result goals = %v, want [%s %s]", got, g1, g2)
	}
	if got := status(t, s, store.TaskID(g3, "e")).Status; got != store.TaskPending {
		t.Errorf("e of a goal outside the run = %s, want pending", got)
	}

	draft, err := s.CreateGoal(ctx, "draft goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = joinedScheduler(s, f, 2, &syncBuf{}).Run(ctx, RunOptions{Goal: g3, Goals: []string{draft.ID}, PollInterval: time.Millisecond})
	if want := CheckGoal(ctx, s, draft.ID); err == nil || err.Error() != want.Error() {
		t.Fatalf("Run with a draft in Goals = %v, want %v", err, want)
	}
}
