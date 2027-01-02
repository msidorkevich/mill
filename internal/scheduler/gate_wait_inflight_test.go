package scheduler

import (
	"context"
	"fmt"
	"testing"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// gateWaitInFlightRunner is a RunTask whose tasks start with an agent, run as an agent command,
// which ends at the test's first command. They follow the commands: a phase (say
// store.PhaseGateWait) stores the task running in that phase and announces it on parked; a
// final status ends the run. Between commands a task blocks on its channel.
type gateWaitInFlightRunner struct {
	s       *store.Store
	cmd     map[string]chan string
	started chan string
	parked  chan string // "<id> <phase>" once the phase is stored
}

func gateWaitInFlightNew(s *store.Store, ids ...string) *gateWaitInFlightRunner {
	r := &gateWaitInFlightRunner{s: s, cmd: map[string]chan string{}, started: make(chan string, 10), parked: make(chan string, 10)}
	for _, id := range ids {
		r.cmd[id] = make(chan string, 4)
	}
	return r
}

func (r *gateWaitInFlightRunner) run(ctx context.Context, id string) (pipeline.Outcome, error) {
	bg := context.WithoutCancel(ctx)
	if err := r.s.SetTaskStatus(bg, id, store.TaskRunning, store.PhaseImplement, ""); err != nil {
		return pipeline.Outcome{}, err
	}
	next := func(ctx context.Context) string {
		select {
		case c := <-r.cmd[id]:
			return c
		case <-ctx.Done():
			return store.TaskBlocked
		}
	}
	var c string
	if ran, err := agentPart(ctx, r.s, id, func(ctx context.Context) error {
		r.started <- id
		c = next(ctx)
		return nil
	}); !ran {
		c, _ = notStarted(err)
	}
	for ; ; c = next(ctx) {
		switch c {
		case store.TaskVerified, store.TaskBlocked, store.TaskPending:
			if err := r.s.SetTaskStatus(bg, id, c, "", ""); err != nil {
				return pipeline.Outcome{}, err
			}
			return pipeline.Outcome{Status: c}, nil
		default:
			if err := r.s.SetTaskStatus(bg, id, store.TaskRunning, c, ""); err != nil {
				return pipeline.Outcome{}, err
			}
			r.parked <- id + " " + c
		}
	}
}

// gateWaitInFlightPark moves each task into phase and waits until the store has it there.
// It fails at once when end, the run moving them, has ended first.
func gateWaitInFlightPark(t *testing.T, r *gateWaitInFlightRunner, end testenv.End, phase string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		r.cmd[id] <- phase
	}
	want := map[string]bool{}
	for _, id := range ids {
		want[id+" "+phase] = true
	}
	for range ids {
		if got := testenv.ReceiveUntil(t, "a task to enter "+phase, r.parked, end); !want[got] {
			t.Fatalf("parked %q, want one of %v", got, want)
		}
	}
}

// gateWaitInFlightStatus returns the task's status as the store has it.
func gateWaitInFlightStatus(t *testing.T, s *store.Store, id string) store.Task {
	t.Helper()
	tk, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

// gateWaitInFlightAwaitRunning waits with testenv.EventuallyUntil until id runs, or end, the
// run starting it, has ended.
func gateWaitInFlightAwaitRunning(t *testing.T, s *store.Store, id string, end testenv.End) {
	t.Helper()
	testenv.EventuallyUntil(t, fmt.Sprintf("%s to start", id), func() bool {
		return gateWaitInFlightStatus(t, s, id).Status == store.TaskRunning
	}, end)
}

// gateWaitInFlightStaysPending lets Run poll the store twice after the state the test set, so
// at least one whole poll saw it, and checks id is still pending, held back by max_in_flight.
func gateWaitInFlightStaysPending(t *testing.T, s *store.Store, p *poller, id string, maxInFlight int, end testenv.End) {
	t.Helper()
	p.poke(t, end)
	p.poke(t, end)
	tk := gateWaitInFlightStatus(t, s, id)
	want := fmt.Sprintf("waiting: max_in_flight = %d tasks started", maxInFlight)
	if tk.Status != store.TaskPending || tk.WaitReason != want {
		t.Fatalf("%s = %s, wait reason %q; want pending with %q", id, tk.Status, tk.WaitReason, want)
	}
}

// gateWaitInFlightPokeStart lets Run poll until a task starts and checks it is want. It fails
// at once when end, the run starting it, has ended first.
func gateWaitInFlightPokeStart(t *testing.T, p *poller, r *gateWaitInFlightRunner, want string, end testenv.End) {
	t.Helper()
	hang := testenv.HangContext(t)
	for {
		select {
		case got := <-r.started:
			if got != want {
				t.Fatalf("started %s, want %s", got, want)
			}
			return
		case p.tick <- struct{}{}:
		case <-end.C:
			select {
			case got := <-r.started:
				if got != want {
					t.Fatalf("started %s, want %s", got, want)
				}
				return
			default:
			}
			t.Fatalf("%s while waiting for %s to start; it can no longer happen", end.What, want)
		case <-hang.Done():
			t.Fatalf("waited until the test's deadline for %s to start", want)
		}
	}
}

// gateWaitInFlightTick ends every wait of Run until ctx ends, so the run can finish.
func gateWaitInFlightTick(ctx context.Context, p *poller) {
	go func() {
		for {
			select {
			case p.tick <- struct{}{}:
			case <-ctx.Done():
				return
			}
		}
	}()
}

func TestGateWaitInFlightTasksWaitingForGateLetAThirdTaskStart(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{store.PhaseGateWait, store.PhaseLoadWait} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c"})
			a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
			r := gateWaitInFlightNew(s, a, b, c)
			sch := &Scheduler{Store: s, MaxParallel: 2, MaxInFlight: 2, RunTask: r.run, Sleep: pollSleep}
			ch, ended := swsRunGoal(context.Background(), sch, g, Options{})

			testenv.ReceiveUntil(t, "a task to start", r.started, ended)
			testenv.ReceiveUntil(t, "a task to start", r.started, ended)
			if st := gateWaitInFlightStatus(t, s, c); st.Status != store.TaskPending {
				t.Fatalf("c = %s with a and b running agents, want pending", st.Status)
			}
			// a and b wait for a gate: neither counts against max_in_flight, so c starts.
			gateWaitInFlightPark(t, r, ended, phase, a, b)
			gateWaitInFlightAwaitRunning(t, s, c, ended)
			if got := testenv.ReceiveUntil(t, "c to start", r.started, ended); got != c {
				t.Fatalf("started %s, want %s", got, c)
			}
			for _, id := range []string{a, b, c} {
				r.cmd[id] <- store.TaskVerified
			}
			if res := wait(t, ch); res.err != nil || res.res.Status != store.GoalDone {
				t.Fatalf("RunGoal = %+v, %v", res.res, res.err)
			}
		})
	}
}

func TestGateWaitInFlightTaskInOtherPhaseStillCounts(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c"})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	r := gateWaitInFlightNew(s, a, b, c)
	p := newPoller()
	sch := &Scheduler{Store: s, MaxParallel: 2, MaxInFlight: 2, RunTask: r.run, Sleep: p.sleep}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, ended := swsRunGoal(ctx, sch, g, Options{})

	testenv.ReceiveUntil(t, "a task to start", r.started, ended)
	testenv.ReceiveUntil(t, "a task to start", r.started, ended)
	// a and b run their gates: both agent slots are free, but both still count in flight.
	gateWaitInFlightPark(t, r, ended, store.PhaseGate, a, b)
	gateWaitInFlightStaysPending(t, s, p, c, 2, ended)
	// Once a waits for a gate slot instead, c starts.
	gateWaitInFlightPark(t, r, ended, store.PhaseGateWait, a)
	gateWaitInFlightPokeStart(t, p, r, c, ended)
	gateWaitInFlightAwaitRunning(t, s, c, ended)
	for _, id := range []string{a, b, c} {
		r.cmd[id] <- store.TaskVerified
	}
	gateWaitInFlightTick(ctx, p)
	if res := wait(t, ch); res.err != nil || res.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v", res.res, res.err)
	}
}

func TestGateWaitInFlightCommandStillCounts(t *testing.T) {
	t.Parallel()
	s, g, _, id := kwGoal(t, store.CommandRetryHeld, task{id: "a"}, task{id: "b"}, task{id: "c"})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	r := gateWaitInFlightNew(s, a, b, c)
	kw := newFakeCommand(s)
	p := newPoller()
	sch := &Scheduler{Store: s, MaxParallel: 2, MaxInFlight: 2, RunTask: r.run, Sleep: p.sleep}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, ended := swsRunAll(ctx, sch, RunOptions{Goal: g, Commands: kw})

	kw.swsWaitStart(t, ended)
	if got := testenv.ReceiveUntil(t, "a to start", r.started, ended); got != a {
		t.Fatalf("started %s, want %s", got, a)
	}
	// a waits for a gate: it leaves room for b, next to the keeper work item.
	gateWaitInFlightPark(t, r, ended, store.PhaseGateWait, a)
	gateWaitInFlightPokeStart(t, p, r, b, ended)
	// b runs its gate: it gives back its agent slot but still counts, and so does the keeper
	// work item: c waits although a free agent slot is left.
	gateWaitInFlightPark(t, r, ended, store.PhaseGate, b)
	gateWaitInFlightStaysPending(t, s, p, c, 2, ended)
	kw.release <- nil
	gateWaitInFlightPokeStart(t, p, r, c, ended)
	testenv.EventuallyUntil(t, "the keeper work to be recorded done", func() bool {
		return kwItem(t, s, id).State == store.CommandDone
	}, ended)
	for _, id := range []string{a, b, c} {
		r.cmd[id] <- store.TaskVerified
	}
	gateWaitInFlightTick(ctx, p)
	if res := waitAll(t, ch); resultOf(res.res, g).Status != store.GoalDone {
		t.Fatalf("Run = %+v", res.res)
	}
}
