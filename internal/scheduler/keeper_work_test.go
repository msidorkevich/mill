package scheduler

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/pipeline"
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

// kwHeldStart runs a goal of one task a next to keeper work of kind with the given limits and
// proves that a's agent does not start while the keeper work runs and starts once it ended; a
// has status want while it waits.
func kwHeldStart(t *testing.T, kind string, maxParallel, maxInFlight int, want string) {
	t.Helper()
	s, g, _, id := kwGoal(t, kind, task{id: "a"})
	a := store.TaskID(g, "a")
	f := newFake(s)
	kw := newFakeCommand(s)
	p := &ssSleeper{}
	// Live limits make the run poll even when it is full, so the polls below happen.
	limits := func() (int, int, int) { return maxParallel, maxInFlight, 0 }
	sch := &Scheduler{Store: s, MaxParallel: maxParallel, MaxInFlight: maxInFlight, Limits: limits, RunTask: f.run, Sleep: p.sleep}
	ch, ended := swsRunAll(context.Background(), sch, RunOptions{Goal: g, Commands: kw})

	kw.swsWaitStart(t, ended)
	// Run polls several times while the keeper work holds the only room: a's agent does not start.
	p.ssAwaitWaits(t, 3, ended)
	f.noStart(t)
	if st := status(t, s, a); st.Status != want {
		t.Fatalf("a = %s while keeper work holds the room, want %s", st.Status, want)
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
	kwHeldStart(t, store.CommandRetryHeld, 1, 1, store.TaskPending)
}

func TestSchedulerCommandCIFixHoldsAnAgentSlot(t *testing.T) {
	t.Parallel()
	kwHeldStart(t, store.CommandCIFix, 1, 2, store.TaskRunning)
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

// kwSlotTaken runs a goal of a task a whose agent holds the only agent slot until done is closed
// (and then finds the login of out.AuthRunner expired, when set) and that then returns out, queues a ci-fix item once a started and returns when a poll claimed the
// item and found no slot for it. ended is the End of the goroutine running Run.
func kwSlotTaken(t *testing.T, out pipeline.Outcome) (s *store.Store, kw *fakeCommand, id int64, done chan struct{}, ch chan runAllResult, ended testenv.End) {
	t.Helper()
	s, g := newGoal(t, task{id: "k"}, task{id: "a"})
	k, a := store.TaskID(g, "k"), store.TaskID(g, "a")
	ctx := context.Background()
	for _, st := range []string{store.TaskRunning, store.TaskVerified} {
		if err := s.SetTaskStatus(ctx, k, st, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	started := make(chan string, 1)
	done = make(chan struct{})
	run := func(ctx context.Context, id string) (pipeline.Outcome, error) {
		if err := agentcmd.Run(ctx, agentcmd.Deps{Store: s}, agentcmd.Input{Task: id, Attempt: 1, Role: "implementer"}, 0, "test",
			agentcmd.Job{Runner: "fake", Run: func(context.Context) (agentcmd.End, error) {
				started <- id
				<-done
				return agentcmd.End{State: store.CommandDone, PauseRunner: out.AuthRunner}, nil
			}}); err != nil {
			return pipeline.Outcome{}, err
		}
		if out.Status != "" {
			for _, st := range []string{store.TaskRunning, out.Status} {
				if err := s.SetTaskStatus(context.WithoutCancel(ctx), id, st, "", ""); err != nil {
					return pipeline.Outcome{}, err
				}
			}
		}
		return out, nil
	}
	kw = newFakeCommand(s)
	logs := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 2, RunTask: run, Sleep: pollSleep, Out: logs}
	ch, ended = swsRunAll(ctx, sch, RunOptions{Goal: g, Commands: kw})
	if got := testenv.ReceiveUntil(t, "a to start", started, ended); got != a {
		t.Fatalf("started %s, want %s", got, a)
	}
	id = kwQueue(t, s, store.CommandCIFix, k)
	testenv.EventuallyUntil(t, "the ci-fix item to wait for an agent slot", func() bool {
		return strings.Contains(logs.String(), "keeper ci-fix waits for a free agent slot")
	}, ended)
	if got := kwItem(t, s, id); got.State != store.CommandRunning {
		t.Fatalf("keeper work = %s while it waits for a slot, want running", got.State)
	}
	return s, kw, id, done, ch, ended
}

func TestSchedulerCommandCIFixWaitsForAFreeAgentSlot(t *testing.T) {
	t.Parallel()
	s, kw, id, done, ch, ended := kwSlotTaken(t, pipeline.Outcome{Status: store.TaskVerified})
	close(done)
	// a's slot comes free: the waiting item starts with it.
	if got := kw.swsWaitStart(t, ended); got.ID != id {
		t.Fatalf("started keeper work %d, want %d", got.ID, id)
	}
	kw.release <- nil
	waitAll(t, ch)
	if got := kwItem(t, s, id); got.State != store.CommandDone {
		t.Fatalf("keeper work = %s, want done", got.State)
	}
}

func TestSchedulerCommandCIFixIsQueuedAgainWhenAgentsArePaused(t *testing.T) {
	t.Parallel()
	s, kw, id, done, ch, ended := kwSlotTaken(t, pipeline.Outcome{AuthExpired: true, AuthRunner: "fake"})
	// a's runner login expired: the slot a frees starts no agent, so the item never runs.
	close(done)
	r := testenv.ReceiveUntil(t, "the end of Run", ch, ended)
	var ae *AuthError
	if !errors.As(r.err, &ae) {
		t.Fatalf("Run = %v, want an AuthError", r.err)
	}
	select {
	case w := <-kw.started:
		t.Fatalf("keeper work %d ran while agents were paused", w.ID)
	default:
	}
	if got := kwItem(t, s, id); got.State != store.CommandQueued || got.Outcome != "" {
		t.Fatalf("keeper work = %s %q after the run, want queued for a later claim to take up", got.State, got.Outcome)
	}
}

// kwSlotHeldOutside returns agent slots of size 1 whose only slot is held outside the
// scheduler, as the keeper's resolver holds one of the slots mill run shares with it.
func kwSlotHeldOutside(t *testing.T) *AgentSlots {
	t.Helper()
	slots := NewAgentSlots(1)
	release, ok := slots.TryTake()
	if !ok {
		t.Fatal("TryTake on fresh agent slots failed")
	}
	t.Cleanup(release)
	return slots
}

// kwClaimable asserts that item id can be claimed again by another process's claimer: it is
// queued and the claim on its task was released.
func kwClaimable(t *testing.T, s *store.Store, id int64) {
	t.Helper()
	w, ok, err := s.ClaimCommand(context.Background(), store.NewClaimer("later"), kwAt)
	if err != nil || !ok || w.ID != id {
		t.Fatalf("a later claim = %+v %v %v, want item %d", w, ok, err, id)
	}
}

func TestSchedulerCommandCIFixWithTheOnlySlotHeldOutsideEndsQueued(t *testing.T) {
	t.Parallel()
	s, g, _, id := kwGoal(t, store.CommandCIFix)
	kw := newFakeCommand(s)
	logs := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, Slots: kwSlotHeldOutside(t), RunTask: newFake(s).run, Sleep: pollSleep, Out: logs}
	// No task runs and the only agent slot is held outside: the run ends with the item unstarted.
	if _, err := sch.Run(context.Background(), RunOptions{Goal: g, Commands: kw}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(logs.String(), "keeper ci-fix waits for a free agent slot") {
		t.Fatalf("the run did not claim the ci-fix item; log:\n%s", logs.String())
	}
	select {
	case w := <-kw.started:
		t.Fatalf("keeper work %d ran without an agent slot", w.ID)
	default:
	}
	if got := kwItem(t, s, id); got.State != store.CommandQueued || got.Outcome != "" {
		t.Fatalf("keeper work = %s %q after the run, want queued, not stuck running", got.State, got.Outcome)
	}
	kwClaimable(t, s, id)
}

func TestSchedulerCommandGateStartsWhileACIFixWaitsForASlot(t *testing.T) {
	t.Parallel()
	s, g, _, fix := kwGoal(t, store.CommandCIFix, task{id: "k2"})
	k2 := store.TaskID(g, "k2")
	ctx := context.Background()
	for _, st := range []string{store.TaskRunning, store.TaskVerified} {
		if err := s.SetTaskStatus(ctx, k2, st, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	// Queued after the ci-fix item, so it is claimed only once the ci-fix item was.
	gate := kwQueue(t, s, store.CommandRetryHeld, k2)
	kw := newFakeCommand(s)
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 2, Slots: kwSlotHeldOutside(t), RunTask: newFake(s).run, Sleep: pollSleep}
	ch, ended := swsRunAll(ctx, sch, RunOptions{Goal: g, Commands: kw})

	// The ci-fix item waits for the slot held outside; the gate item behind it needs none.
	if got := kw.swsWaitStart(t, ended); got.ID != gate {
		t.Fatalf("started keeper work %d (%s), want the gate item %d", got.ID, got.Kind, gate)
	}
	if got := kwItem(t, s, fix); got.State != store.CommandRunning {
		t.Fatalf("ci-fix item = %s while the gate item runs, want running (claimed, waiting)", got.State)
	}
	kw.release <- nil
	waitAll(t, ch)
	if got := kwItem(t, s, gate); got.State != store.CommandDone {
		t.Fatalf("gate item = %s, want done", got.State)
	}
	if got := kwItem(t, s, fix); got.State != store.CommandQueued {
		t.Fatalf("ci-fix item = %s after the run, want queued", got.State)
	}
	kwClaimable(t, s, fix)
}
