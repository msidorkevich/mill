package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

var kwAt = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

// fakeCommand is a RunOptions.Commands over the store's queue. Each Run announces its
// item on started and returns what release sends, or the context's error once it ends.
type fakeCommand struct {
	s       *store.Store
	claimer store.Claimer
	started chan store.Command
	release chan error
}

func newFakeCommand(s *store.Store) *fakeCommand {
	return &fakeCommand{s: s, claimer: store.NewClaimer("keeper"),
		started: make(chan store.Command, 10), release: make(chan error, 10)}
}

func (k *fakeCommand) Claim(ctx context.Context) (store.Command, bool, error) {
	return k.s.ClaimCommand(ctx, k.claimer, kwAt)
}

func (k *fakeCommand) Run(ctx context.Context, w store.Command) error {
	k.started <- w
	select {
	case err := <-k.release:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// waitStart returns the next keeper work item started.
func (k *fakeCommand) waitStart(t *testing.T) store.Command {
	t.Helper()
	return testenv.Receive(t, "keeper work to start", k.started)
}

// swsWaitStart is waitStart that fails at once, naming end, when end.C is closed before
// keeper work starts.
func (k *fakeCommand) swsWaitStart(t *testing.T, end testenv.End) store.Command {
	t.Helper()
	return testenv.ReceiveUntil(t, "keeper work to start", k.started, end)
}

// kwGoal stores a goal with a verified task k, the task keeper work is queued on, and the
// given tasks; it queues keeper work of kind on k and returns the store, goal, k and item id.
func kwGoal(t *testing.T, kind string, tasks ...task) (*store.Store, string, string, int64) {
	t.Helper()
	s, g := newGoal(t, append([]task{{id: "k"}}, tasks...)...)
	k := store.TaskID(g, "k")
	ctx := context.Background()
	for _, st := range []string{store.TaskRunning, store.TaskVerified} {
		if err := s.SetTaskStatus(ctx, k, st, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	return s, g, k, kwQueue(t, s, kind, k)
}

// kwQueue queues keeper work of kind on task k and returns its id.
func kwQueue(t *testing.T, s *store.Store, kind, k string) int64 {
	t.Helper()
	id, _, err := s.QueueCommand(context.Background(), store.QueueSpec{Kind: kind, TaskID: k, Reason: "reason"}, kwAt)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// kwItem returns keeper work id as the store has it.
func kwItem(t *testing.T, s *store.Store, id int64) store.Command {
	t.Helper()
	var state, outcome string
	if err := s.DB().QueryRow(`SELECT status, outcome FROM commands WHERE id = ?`, id).Scan(&state, &outcome); err != nil {
		t.Fatalf("read keeper work %d: %v", id, err)
	}
	return store.Command{ID: id, State: state, Outcome: outcome}
}

func TestSchedulerCommandStartsQueuedItemAndRecordsItDone(t *testing.T) {
	t.Parallel()
	s, g, k, id := kwGoal(t, store.CommandRetryHeld, task{id: "a"})
	a := store.TaskID(g, "a")
	f := newFake(s, a)
	kw := newFakeCommand(s)
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 2, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunAll(context.Background(), sch, RunOptions{Goal: g, Commands: kw})

	w := kw.swsWaitStart(t, ended)
	if w.ID != id || w.TaskID != k || w.State != store.CommandRunning {
		t.Fatalf("started %+v, want running item %d on %s", w, id, k)
	}
	// A gate item holds no agent slot: a starts next to it.
	if got := f.waitStartUntil(t, ended); got != a {
		t.Fatalf("started %s, want %s", got, a)
	}
	kw.release <- nil
	testenv.EventuallyUntil(t, "the keeper work to be recorded done", func() bool {
		return kwItem(t, s, id).State == store.CommandDone
	}, ended)
	f.release[a] <- store.TaskVerified
	waitAll(t, ch)
	if got := kwItem(t, s, id); got.State != store.CommandDone || got.Outcome != "" {
		t.Fatalf("keeper work = %s %q, want done with no outcome", got.State, got.Outcome)
	}
}

func TestSchedulerCommandFailingRunRecordsFailedWithErrorText(t *testing.T) {
	t.Parallel()
	s, g, _, id := kwGoal(t, store.CommandCIFix)
	kw := newFakeCommand(s)
	kw.release <- errors.New("the ci fix pushed nothing")
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: newFake(s).run, Sleep: pollSleep}
	if _, err := sch.Run(context.Background(), RunOptions{Goal: g, Commands: kw}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	kw.waitStart(t)
	if got := kwItem(t, s, id); got.State != store.CommandFailed || got.Outcome != "the ci fix pushed nothing" {
		t.Fatalf("keeper work = %s %q, want failed with the error text", got.State, got.Outcome)
	}
}

func TestSchedulerCommandTaskBecomingReadyStartsWithoutWaitingForIt(t *testing.T) {
	t.Parallel()
	s, g, _, id := kwGoal(t, store.CommandCIFix, task{id: "a"}, task{id: "b", deps: []string{"a"}})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s, a, b)
	kw := newFakeCommand(s)
	sch := &Scheduler{Store: s, MaxParallel: 2, MaxInFlight: 2, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunAll(context.Background(), sch, RunOptions{Goal: g, Commands: kw})

	kw.swsWaitStart(t, ended)
	if got := f.waitStartUntil(t, ended); got != a {
		t.Fatalf("started %s, want %s", got, a)
	}
	f.release[a] <- store.TaskVerified
	// b becomes ready while the keeper work is still held by its release channel.
	if got := f.waitStartUntil(t, ended); got != b {
		t.Fatalf("started %s, want %s", got, b)
	}
	if got := kwItem(t, s, id); got.State != store.CommandRunning {
		t.Fatalf("keeper work = %s while b started, want running", got.State)
	}
	f.release[b] <- store.TaskVerified
	kw.release <- nil
	waitAll(t, ch)
	if got := kwItem(t, s, id); got.State != store.CommandDone {
		t.Fatalf("keeper work = %s, want done", got.State)
	}
}

// kwHeldStart runs a goal of one task a next to keeper work of kind with max_parallel and
// max_in_flight 1 and proves that a stays pending while the keeper work runs and starts once it
// ended.
func kwHeldStart(t *testing.T, kind string) {
	t.Helper()
	s, g, _, id := kwGoal(t, kind, task{id: "a"})
	a := store.TaskID(g, "a")
	f := newFake(s)
	kw := newFakeCommand(s)
	p := &ssSleeper{}
	// Live limits make the run poll even when it is full, so the polls below happen.
	limits := func() (int, int, int) { return 1, 1, 0 }
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 1, Limits: limits, RunTask: f.run, Sleep: p.sleep}
	ch, ended := swsRunAll(context.Background(), sch, RunOptions{Goal: g, Commands: kw})

	kw.swsWaitStart(t, ended)
	// Run polls several times while the keeper work holds the only room: a's agent does not start.
	p.ssAwaitWaits(t, 3, ended)
	f.noStart(t)
	if st := status(t, s, a); st.Status != store.TaskPending {
		t.Fatalf("a = %s while keeper work holds the room, want pending", st.Status)
	}
	kw.release <- nil
	if got := f.waitStartUntil(t, ended); got != a {
		t.Fatalf("started %s, want %s", got, a)
	}
	waitAll(t, ch)
	if got := kwItem(t, s, id); got.State != store.CommandDone {
		t.Fatalf("keeper work = %s, want done", got.State)
	}
}

func TestSchedulerCommandCountsAgainstMaxInFlight(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{store.CommandRetryHeld, store.CommandCIFix} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			kwHeldStart(t, kind)
		})
	}
}

func TestSchedulerCommandInterruptedRunLeavesItemRunning(t *testing.T) {
	t.Parallel()
	s, g, _, id := kwGoal(t, store.CommandRetryHeld)
	kw := newFakeCommand(s)
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: newFake(s).run, Sleep: pollSleep}
	ctx, cancel := context.WithCancel(context.Background())
	ch, ended := swsRunAll(ctx, sch, RunOptions{Goal: g, Commands: kw})

	kw.swsWaitStart(t, ended)
	cancel()
	waitAll(t, ch)
	if got := kwItem(t, s, id); got.State != store.CommandRunning {
		t.Fatalf("keeper work = %s after an interrupted run, want running", got.State)
	}
}
