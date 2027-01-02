package scheduler

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// steQueued waits until task id runs with its one attempt queued and returns that command.
func steQueued(t *testing.T, s *store.Store, id string, end testenv.End) store.Command {
	t.Helper()
	var cmd store.Command
	testenv.EventuallyUntil(t, "the attempt of "+id+" to be queued", func() bool {
		cmds := aexCommands(t, s, id)
		if len(cmds) != 1 || cmds[0].State != store.CommandQueued || status(t, s, id).Status != store.TaskRunning {
			return false
		}
		cmd = cmds[0]
		return true
	}, end)
	return cmd
}

// steOther returns the one of a and b that is not id.
func steOther(id, a, b string) string {
	if id == a {
		return b
	}
	return a
}

func TestStartEnqueuesAttemptOfSecondTaskWhileTheFirstHoldsTheOnlySlot(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s, a, b)
	slots := NewAgentSlots(1)
	p := &ssSleeper{}
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 2, Slots: slots, RunTask: f.run, Sleep: p.sleep}
	ch, end := swsRunGoal(context.Background(), sch, g, Options{})

	first := f.waitStartUntil(t, end)
	second := steOther(first, a, b)
	cmd := steQueued(t, s, second, end)
	p.ssAwaitWaits(t, 3, end)
	f.noStart(t)
	if n := slots.a.heldCount(); n != 1 {
		t.Fatalf("%d agent slots are held, want only the running attempt's", n)
	}
	if got := swrReason(t, s, second); got != "" {
		t.Fatalf("wait reason of the started task = %q, want none", got)
	}
	f.release[first] <- store.TaskVerified
	if got := f.waitStartUntil(t, end); got != second {
		t.Fatalf("attempt of %s started, want %s", got, second)
	}
	f.release[second] <- store.TaskVerified
	swrEnd(t, s, ch, a, b)
	if c := aexCommand(t, s, cmd.ID); c.State != store.CommandDone {
		t.Fatalf("the queued attempt ended %s, want done", c.State)
	}
}

func TestStartEnqueuesAndRunsNoMoreAgentsThanTheLiveMaxParallel(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c"}, task{id: "d"}, task{id: "e"})
	var ids []string
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		ids = append(ids, store.TaskID(g, id))
	}
	f := newFake(s, ids...)
	lim := &liveCfgLimits{parallel: 1, in: 5}
	p := &ssSleeper{}
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 5, Limits: lim.get, RunTask: f.run, Sleep: p.sleep}
	ch, end := swsRunGoal(context.Background(), sch, g, Options{})

	var running []string
	// starts waits for n agents to start and checks that polls start no other one.
	starts := func(n int) {
		t.Helper()
		for range n {
			running = append(running, f.waitStartUntil(t, end))
		}
		p.ssAwaitWaits(t, 3, end)
		f.noStart(t)
	}
	ends := func() {
		f.release[running[0]] <- store.TaskVerified
		running = running[1:]
	}
	starts(1)
	lim.set(3, 5)
	starts(2)
	// Lowered to 2 with three agents running: the first that ends frees no slot.
	lim.set(2, 5)
	p.ssAwaitWaits(t, 2, end)
	ends()
	starts(0)
	ends()
	starts(1)
	ends()
	starts(1)
	ends()
	ends()
	swrEnd(t, s, ch, ids...)
	if f.maxActive != 3 {
		t.Fatalf("at most %d agents ran at once, want 3, the highest limit", f.maxActive)
	}
}

func TestStartEnqueuesTaskInItsGateHoldsNoAgentSlot(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	r := gateWaitInFlightNew(s, a, b)
	slots := NewAgentSlots(1)
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 2, Slots: slots, RunTask: r.run, Sleep: pollSleep}
	ch, end := swsRunGoal(context.Background(), sch, g, Options{})

	first := testenv.ReceiveUntil(t, "the first attempt", r.started, end)
	gateWaitInFlightPark(t, r, end, store.PhaseGate, first)
	// The gate of the first task leaves the only slot to the attempt of the other.
	second := testenv.ReceiveUntil(t, "the other attempt", r.started, end)
	gateWaitInFlightPark(t, r, end, store.PhaseGate, second)
	testenv.EventuallyUntil(t, "the slot to be free with both tasks in their gates", slots.Free, end)
	for _, id := range []string{a, b} {
		if st := status(t, s, id); st.Status != store.TaskRunning || st.Phase != store.PhaseGate {
			t.Fatalf("%s = %s/%s, want running in its gate", id, st.Status, st.Phase)
		}
	}
	r.cmd[a] <- store.TaskVerified
	r.cmd[b] <- store.TaskVerified
	swrEnd(t, s, ch, a, b)
}

func TestStartEnqueuesPutsTaskWithQueuedAttemptBackToPendingWhenTheLoginExpires(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c"})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	out := &syncBuf{}
	p := newPipeline(t, s, runner.FakeScript{}, out)
	tasks, hold := map[string]runner.Script{}, map[string]chan struct{}{}
	expire := make(chan struct{})
	for _, id := range []string{a, b, c} {
		tasks[id] = runner.Script{runner.RoleImplementer: {{AuthError: "Failed to authenticate"}}}
		hold[id] = expire
	}
	r := &authPauseRunner{fake: runner.NewFake(runner.FakeScript{Tasks: tasks}), hold: hold}
	p.Runner = r
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 2, RunTask: p.Run, Out: out, Sleep: pollSleep}
	ch, end := swsRunGoal(context.Background(), sch, g, Options{})

	authPauseWait(t, "an agent to start", func() bool { return len(r.snapshot()) == 1 }, end)
	first := strings.Fields(r.snapshot()[0])[1]
	second := steOther(first, a, b)
	cmd := steQueued(t, s, second, end)
	close(expire)
	var auth *AuthError
	if res := wait(t, ch, out.String); !errors.As(res.err, &auth) || auth.Runner != "fake" {
		t.Fatalf("RunGoal = %v, want an AuthError for the fake runner", res.err)
	}
	if evs := r.snapshot(); len(evs) != 2 {
		t.Fatalf("events = %v, want one agent start and its auth result", evs)
	}
	for _, id := range []string{first, second} {
		if st := status(t, s, id); st.Status != store.TaskPending || st.Reason != pipeline.AuthReason("fake") {
			t.Errorf("%s = %s %q, want pending until the login is renewed", id, st.Status, st.Reason)
		}
	}
	if st := status(t, s, c); st.Status != store.TaskPending {
		t.Errorf("c = %s, want pending: it never started", st.Status)
	}
	if got := aexCommand(t, s, cmd.ID); got.State != store.CommandSkipped {
		t.Errorf("the queued attempt is %s, want skipped", got.State)
	}
	if as, err := s.Attempts(context.Background(), second); err != nil || len(as) != 0 {
		t.Errorf("%s attempts = %+v, %v; want none", second, as, err)
	}
}

func TestStartEnqueuesAttemptLeftQueuedByAStoppedRunRunsOnceInTheNext(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s, a, b)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 2, RunTask: f.run, Sleep: pollSleep}
	ch, end := swsRunGoal(ctx, sch, g, Options{})
	second := steOther(f.waitStartUntil(t, end), a, b)
	cmd := steQueued(t, s, second, end)
	cancel()
	if r := wait(t, ch); r.err != nil {
		t.Fatal(r.err)
	}
	if c := aexCommand(t, s, cmd.ID); c.State != store.CommandQueued {
		t.Fatalf("the attempt is %s after the stopped run, want queued", c.State)
	}

	next := newFake(s)
	sch = &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 2, RunTask: next.run, Sleep: pollSleep}
	if r, err := sch.RunGoal(context.Background(), g, Options{}); err != nil || r.Status != store.GoalDone {
		t.Fatalf("second run = %+v, %v", r, err)
	}
	if c := aexCommand(t, s, cmd.ID); c.State != store.CommandDone {
		t.Fatalf("the attempt is %s after the next run, want done", c.State)
	}
	n := 0
	for _, ev := range append(f.events, next.events...) {
		if ev == "start "+second {
			n++
		}
	}
	if st := aexEvents(t, s, "command-started", second); n != 1 || st != 1 {
		t.Fatalf("the attempt ran %d times with %d started events, want once", n, st)
	}
}

// A queued attempt of a limited runner does not keep the run from ending: it meets the limit.
func TestStartEnqueuesRunEndsWhenTheRunnerOfAQueuedAttemptIsLimited(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s)
	f.limits[a], f.limits[b] = time.Time{}, time.Time{}
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 2, RunTask: f.run, Sleep: pollSleep}
	r, err := sch.RunGoal(context.Background(), g, Options{})
	if err != nil || r.Status != store.GoalBlocked || !strings.Contains(r.Reason, "rate limited") {
		t.Fatalf("RunGoal = %+v, %v; want blocked by the limit", r, err)
	}
}

func TestStartEnqueuesCheckBeforeAStartWaitsForAFreeSlotAndRunsWithoutTheDesk(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"})
	a := store.TaskID(g, "a")
	baseCheckBlockOnBase(t, s, a)
	slots := NewAgentSlots(1)
	release, _ := slots.TryTake()
	f := newFake(s)
	p := &ssSleeper{}
	type call struct{ free, desk bool }
	calls := make(chan call, 10)
	check := func(ctx context.Context, _ store.Task) (string, error) {
		calls <- call{free: slots.Free(), desk: agentcmd.DeskFrom(ctx) != nil}
		return "", nil
	}
	desk := agentcmd.NewDesk()
	sch := &Scheduler{Store: s, MaxParallel: 1, Slots: slots, Desk: desk, RunTask: f.run, Sleep: p.sleep}
	ch, end := swsRunGoal(agentcmd.WithDesk(context.Background(), desk), sch, g, Options{RetryBlocked: true, BaseCheck: check})

	p.ssAwaitWaits(t, 3, end)
	if st := status(t, s, a); st.Status != store.TaskPending || len(calls) != 0 {
		t.Fatalf("a = %s after %d checks while no slot is free, want pending and none", st.Status, len(calls))
	}
	release()
	if got := testenv.ReceiveUntil(t, "the check", calls, end); got.free || got.desk {
		t.Fatalf("check ran with a slot free %v and under the desk %v, want neither", got.free, got.desk)
	}
	swrEnd(t, s, ch, a)
	if len(calls) != 0 || !slots.Free() {
		t.Fatalf("%d more checks, slot free %v; want none and the slot given back", len(calls), slots.Free())
	}
}

// steCommand is a fakeCommand that reports whether its items run under a desk.
type steCommand struct {
	*fakeCommand
	desk chan bool
}

func (c *steCommand) Run(ctx context.Context, w store.Command) error {
	c.desk <- agentcmd.DeskFrom(ctx) != nil
	return c.fakeCommand.Run(ctx, w)
}

func TestStartEnqueuesRunsCIFixUnderTheDesk(t *testing.T) {
	t.Parallel()
	s, g, _, _ := kwGoal(t, store.CommandCIFix)
	kw := &steCommand{fakeCommand: newFakeCommand(s), desk: make(chan bool, 1)}
	kw.release <- nil
	desk := agentcmd.NewDesk()
	sch := &Scheduler{Store: s, MaxParallel: 1, Desk: desk, RunTask: newFake(s).run, Sleep: pollSleep}
	if _, err := sch.Run(agentcmd.WithDesk(context.Background(), desk), RunOptions{Goal: g, Commands: kw}); err != nil {
		t.Fatal(err)
	}
	if !testenv.Receive(t, "the ci-fix item to run", kw.desk) {
		t.Fatal("the ci-fix item ran without the desk, so its attempts are not queued for the executor")
	}
}

func TestStartEnqueuesResumesAPausedRunnerOnceItsLimitHoldIsCleared(t *testing.T) {
	t.Parallel()
	for _, loggedOut := range []bool{false, true} {
		s, _ := newGoal(t, task{id: "a"})
		clock := &limitWaitClock{now: time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local)}
		sch := &Scheduler{Store: s, Now: clock.Now, Sleep: clock.Sleep}
		st := &runState{desk: agentcmd.NewDesk(), auth: map[string]bool{}, limits: map[string]*limitHit{"fake": {}}}
		st.pauseRunner("fake")
		if loggedOut {
			st.auth["fake"] = true
		}
		if err := sch.waitForLimit(context.Background(), context.Background(), st, "fake"); err != nil {
			t.Fatal(err)
		}
		if got := st.desk.Paused("fake"); got != loggedOut || st.pausedRunner("") != loggedOut {
			t.Errorf("logged out %v: paused = %v after the limit's hold, want %v", loggedOut, got, loggedOut)
		}
	}
}
