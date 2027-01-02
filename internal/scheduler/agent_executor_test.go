package scheduler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// aexRun is a run whose tasks leave their attempts at its desk.
type aexRun struct {
	s       *store.Store
	desk    *agentcmd.Desk
	entered chan string              // the tasks whose RunTask began
	proceed map[string]chan struct{} // lets RunTask of a task go on
	started chan string              // the tasks whose attempt began
	finish  chan struct{}            // ends one running attempt
	check   func(ctx context.Context) (string, error)
	// notReady is how many more starts of an attempt return ErrNotReady.
	notReady atomic.Int32
}

func aexNew(s *store.Store, tasks ...string) *aexRun {
	r := &aexRun{s: s, desk: agentcmd.NewDesk(), entered: make(chan string, 10), proceed: map[string]chan struct{}{},
		started: make(chan string, 10), finish: make(chan struct{})}
	for _, id := range tasks {
		r.proceed[id] = make(chan struct{})
	}
	return r
}

// attempt runs an attempt of task id through the desk.
func (r *aexRun) attempt(ctx context.Context, id string) error {
	return agentcmd.Run(agentcmd.WithDesk(ctx, r.desk), agentcmd.Deps{Store: r.s, Poll: time.Millisecond},
		agentcmd.Input{Task: id, Attempt: 1, Role: "implementer"}, 0, "test", agentcmd.Job{
			Runner: "claude", Check: r.check,
			Run: func(ctx context.Context) (agentcmd.End, error) {
				if r.notReady.Add(-1) >= 0 {
					return agentcmd.End{}, agentcmd.ErrNotReady
				}
				r.started <- id
				select {
				case <-r.finish:
					return agentcmd.End{State: store.CommandDone}, nil
				case <-ctx.Done():
					return agentcmd.End{}, ctx.Err()
				}
			},
		})
}

// runTask waits for proceed and runs one attempt.
func (r *aexRun) runTask(ctx context.Context, id string) (pipeline.Outcome, error) {
	bg := context.WithoutCancel(ctx)
	if err := r.s.SetTaskStatus(bg, id, store.TaskRunning, "", ""); err != nil {
		return pipeline.Outcome{}, err
	}
	r.entered <- id
	var err error
	select {
	case <-r.proceed[id]:
		err = r.attempt(ctx, id)
	case <-ctx.Done():
		err = ctx.Err()
	}
	out := pipeline.Outcome{Status: store.TaskVerified}
	if err != nil {
		out = pipeline.Outcome{Status: store.TaskBlocked, Reason: err.Error()}
	}
	return out, r.s.SetTaskStatus(bg, id, out.Status, "", out.Reason)
}

// aexAwake blocks the first Release, which an attempt's goroutine calls after Execute and before
// it reports its end to the run.
type aexAwake struct {
	once     sync.Once
	blocked  chan struct{} // closed when the first Release began
	released chan struct{} // lets it return
}

func (a *aexAwake) Acquire() {}

func (a *aexAwake) Release() error {
	a.once.Do(func() {
		close(a.blocked)
		<-a.released
	})
	return nil
}

// aexOutside leaves an attempt of task id, which the run has not in flight, at the desk and
// returns its command and the channel its error comes on. Something must keep the attempt from
// starting until then, or its job may leave the desk before it is seen there.
func (r *aexRun) aexOutside(t *testing.T, ctx context.Context, id string, end testenv.End) (store.Command, chan error) {
	t.Helper()
	ch := make(chan error, 1)
	go func() { ch <- r.attempt(ctx, id) }()
	var cmd store.Command
	testenv.EventuallyUntil(t, "the job of "+id+" to wait at the desk", func() bool {
		cmds := aexCommands(t, r.s, id)
		if len(cmds) == 0 {
			return false
		}
		cmd = cmds[0]
		_, ok := r.desk.Job(cmd.ID)
		return ok
	}, end)
	return cmd, ch
}

// aexCommands returns the queued and running agent commands of the tasks.
func aexCommands(t *testing.T, s *store.Store, ids ...string) []store.Command {
	t.Helper()
	all, err := s.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []store.Command
	for _, c := range all {
		for _, id := range ids {
			if c.Kind == store.CommandAgent && c.TaskID == id {
				out = append(out, c)
			}
		}
	}
	return out
}

func aexCommand(t *testing.T, s *store.Store, id int64) store.Command {
	t.Helper()
	c, err := s.CommandByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// aexAwaitNote waits until queued command id has a note that contains want.
func aexAwaitNote(t *testing.T, s *store.Store, id int64, want string, end testenv.End) {
	t.Helper()
	testenv.EventuallyUntil(t, "a note with "+want, func() bool {
		c := aexCommand(t, s, id)
		return c.State == store.CommandQueued && strings.Contains(c.Waiting, want)
	}, end)
}

// aexEvents counts the events of kind for task id.
func aexEvents(t *testing.T, s *store.Store, kind, id string) int {
	t.Helper()
	evs, err := s.Events(context.Background(), 0, 10000)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Kind == kind && ev.TaskID == id {
			n++
		}
	}
	return n
}

func TestAgentExecutorRunsTwoAttemptsOneAfterTheOtherWithOneSlot(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	r := aexNew(s, a, b)
	slots := NewAgentSlots(1)
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 2, Slots: slots, Desk: r.desk, RunTask: r.runTask, Sleep: pollSleep}
	ch, end := swsRunGoal(testenv.HangContext(t), sch, g, Options{})
	testenv.ReceiveUntil(t, "a task", r.entered, end)
	testenv.ReceiveUntil(t, "the other task", r.entered, end)
	close(r.proceed[a])
	close(r.proceed[b])

	first := testenv.ReceiveUntil(t, "the first attempt", r.started, end)
	second := a
	if first == a {
		second = b
	}
	var waiting store.Command
	testenv.EventuallyUntil(t, "the second attempt to be queued", func() bool {
		cmds := aexCommands(t, s, second)
		if len(cmds) == 1 {
			waiting = cmds[0]
		}
		return len(cmds) == 1
	}, end)
	if waiting.State != store.CommandQueued || slots.a.heldCount() != 1 || slots.Free() {
		t.Fatalf("second attempt %s, %d slots held, free %v; want it queued and only the first one's slot held", waiting.State, slots.a.heldCount(), slots.Free())
	}
	testenv.SendUntil(t, "the first attempt to end", r.finish, struct{}{}, end)
	if got := testenv.ReceiveUntil(t, "the second attempt", r.started, end); got != second {
		t.Fatalf("attempt of %s started, want %s", got, second)
	}
	if c := aexCommands(t, s, first); len(c) != 0 {
		t.Fatalf("the first attempt is still %s while the second runs", c[0].State)
	}
	testenv.SendUntil(t, "the second attempt to end", r.finish, struct{}{}, end)
	if res := wait(t, ch); res.err != nil || res.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v", res.res, res.err)
	}
	if !slots.Free() {
		t.Fatal("no agent slot is free after the run")
	}
	for _, id := range []string{a, b} {
		if st, en := aexEvents(t, s, "command-started", id), aexEvents(t, s, "command-ended", id); st != 1 || en != 1 {
			t.Fatalf("%s: %d started and %d ended events, want 1 each", id, st, en)
		}
	}
}

func TestAgentExecutorStartsAttemptOfPublishedTaskBeforeOlderOneOfPendingTask(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "h"}, task{id: "old"}, task{id: "pub"})
	h, old, pub := store.TaskID(g, "h"), store.TaskID(g, "old"), store.TaskID(g, "pub")
	exqStatus(t, s, pub, store.TaskRunning, store.TaskVerified, store.TaskPublished)
	r := aexNew(s, h)
	slots := NewAgentSlots(1)
	p := &ssSleeper{}
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 3, Slots: slots, Desk: r.desk, RunTask: r.runTask, Sleep: p.sleep}
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	ch, end := swsRunAll(ctx, sch, RunOptions{Task: h})
	testenv.ReceiveUntil(t, "h to run", r.entered, end)
	release := ssAwaitTryTake(t, slots, end)
	oldCmd, oldErr := r.aexOutside(t, ctx, old, end)
	pubCmd, pubErr := r.aexOutside(t, ctx, pub, end)
	if oldCmd.ID >= pubCmd.ID {
		t.Fatalf("commands %d and %d, want the pending task's queued first", oldCmd.ID, pubCmd.ID)
	}
	// A poll that began before the second command was queued may take the first one: it ends.
	p.ssAwaitWaits(t, 2, end)
	release()
	for i, want := range []string{pub, old} {
		if got := testenv.ReceiveUntil(t, "an attempt", r.started, end); got != want {
			t.Fatalf("attempt %d is of %s, want %s", i+1, got, want)
		}
		testenv.SendUntil(t, "the attempt to end", r.finish, struct{}{}, end)
	}
	for _, e := range []chan error{pubErr, oldErr} {
		if err := testenv.Receive(t, "the attempt's result", e); err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	if res := waitAll(t, ch); res.err != nil {
		t.Fatal(res.err)
	}
}

func TestAgentExecutorRecordsWhyAQueuedAttemptDoesNotStart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		outcome pipeline.Outcome // how task x ends before the attempt is queued
		budget  bool
		load    bool
		want    string
	}{
		{name: "budget", budget: true, want: "the goal's budget is spent"},
		{name: "load hold", load: true, want: agentLoadHoldNote},
		{name: "limited runner", outcome: pipeline.Outcome{RateLimited: true, LimitRunner: "claude"}, want: "runner claude rate limited"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, g := newGoal(t, task{id: "h"}, task{id: "x"}, task{id: "k"})
			h, x, k := store.TaskID(g, "h"), store.TaskID(g, "x"), store.TaskID(g, "k")
			exqStatus(t, s, k, store.TaskRunning, store.TaskVerified)
			r := aexNew(s, h, x)
			var held atomic.Bool
			r.check = func(context.Context) (string, error) {
				if tc.budget && held.Load() {
					return tc.want, nil
				}
				return "", nil
			}
			hold := tc.outcome.RateLimited
			xEnd := make(chan struct{})
			sch := &Scheduler{Store: s, MaxParallel: 2, MaxInFlight: 3, Desk: r.desk, Sleep: pollSleep,
				LoadHold: func(context.Context) (bool, error) { return tc.load && held.Load(), nil },
				RunTask: func(ctx context.Context, id string) (pipeline.Outcome, error) {
					if id != x || !hold {
						return r.runTask(ctx, id)
					}
					r.entered <- id
					<-xEnd
					out := tc.outcome
					out.Status, out.Reason = store.TaskBlocked, "runner held"
					bg := context.WithoutCancel(ctx)
					if err := s.SetTaskStatus(bg, id, store.TaskRunning, "", ""); err != nil {
						return out, err
					}
					return out, s.SetTaskStatus(bg, id, out.Status, "", out.Reason)
				}}
			ctx, cancel := context.WithCancel(testenv.HangContext(t))
			defer cancel()
			ch, end := swsRunAll(ctx, sch, RunOptions{Goal: g})
			testenv.ReceiveUntil(t, "a task", r.entered, end)
			testenv.ReceiveUntil(t, "the other task", r.entered, end)
			held.Store(true)
			close(xEnd)
			if hold {
				// The run gives up x's claim once it has recorded how x ended.
				testenv.EventuallyUntil(t, "x to end", func() bool {
					return status(t, s, x).Status == store.TaskBlocked && s.ClaimTasks(ctx, store.NewClaimer("test"), []string{x}) == nil
				}, end)
			}
			// Not under the run's ctx: the end of the desk, which the run leaves open, ends its wait.
			cmd, errs := r.aexOutside(t, testenv.HangContext(t), k, end)
			aexAwaitNote(t, s, cmd.ID, tc.want, end)
			if tc.budget || tc.load {
				held.Store(false)
				testenv.ReceiveUntil(t, "the attempt once its wait is over", r.started, end)
				testenv.SendUntil(t, "the attempt to end", r.finish, struct{}{}, end)
				if err := testenv.Receive(t, "the attempt's result", errs); err != nil {
					t.Fatal(err)
				}
			}
			cancel()
			if res := testenv.Receive(t, "the run to end", ch); res.err != nil {
				t.Fatal(res.err)
			}
			if tc.budget || tc.load {
				return
			}
			r.desk.Close(errors.New("the process ends"))
			if err := testenv.Receive(t, "the attempt's result", errs); err == nil || len(r.started) != 0 {
				t.Fatalf("attempt returned %v with %d attempts started, want an error and none", err, len(r.started))
			}
			if c := aexCommand(t, s, cmd.ID); c.State != store.CommandQueued || !strings.Contains(c.Waiting, tc.want) {
				t.Fatalf("command %s waiting %q, want queued with %q", c.State, c.Waiting, tc.want)
			}
		})
	}
}

func TestAgentExecutorLeavesCommandWithoutPipelineQueuedAndSkipsThoseOfEndedTasks(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "h"}, task{id: "k"}, task{id: "drop"}, task{id: "land"})
	h, k, drop, land := store.TaskID(g, "h"), store.TaskID(g, "k"), store.TaskID(g, "drop"), store.TaskID(g, "land")
	exqStatus(t, s, k, store.TaskRunning, store.TaskVerified)
	exqStatus(t, s, land, store.TaskRunning, store.TaskVerified, store.TaskPublished, store.TaskLanded)
	cmds := map[string]int64{}
	for _, id := range []string{k, drop, land} {
		n, _, err := s.QueueCommand(context.Background(), store.QueueSpec{Kind: store.CommandAgent, TaskID: id, Key: "agent " + id, Reason: "test"}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		cmds[id] = n
	}
	exqStatus(t, s, drop, store.TaskDropped)
	r := aexNew(s, h)
	sch := &Scheduler{Store: s, MaxParallel: 2, Desk: r.desk, RunTask: r.runTask, Sleep: pollSleep}
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	ch, end := swsRunAll(ctx, sch, RunOptions{Task: h})
	aexAwaitNote(t, s, cmds[k], agentNoJobNote, end)
	for id, want := range map[string]string{drop: "its task is dropped", land: "its task is landed"} {
		testenv.EventuallyUntil(t, "the command of "+id+" to be skipped", func() bool {
			c := aexCommand(t, s, cmds[id])
			return c.State == store.CommandSkipped && c.Outcome == want
		}, end)
	}
	cancel()
	waitAll(t, ch)
	if c := aexCommand(t, s, cmds[k]); c.State != store.CommandQueued {
		t.Fatalf("the command no pipeline waits for is %s, want queued", c.State)
	}
}

func TestAgentExecutorStartsAttemptOfTaskInFlightWhileMaxInFlightIsReached(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "k"})
	a, k := store.TaskID(g, "a"), store.TaskID(g, "k")
	exqStatus(t, s, k, store.TaskRunning, store.TaskVerified)
	id, _, err := s.QueueCommand(context.Background(), store.QueueSpec{Kind: store.CommandRetryHeld, TaskID: k, Key: "retry-held k", Reason: "test"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	r, kw := aexNew(s, a), exqNew(s)
	// Two units in flight, a and the keeper item, which holds no agent slot: one slot is free,
	// and no poll comes by itself, as nothing pokes the poller.
	sch := &Scheduler{Store: s, MaxParallel: 2, MaxInFlight: 2, Desk: r.desk, RunTask: r.runTask, Sleep: newPoller().sleep}
	ch, end := swsRunAll(testenv.HangContext(t), sch, RunOptions{Goal: g, Commands: kw})
	exqWant(t, kw.exqStart(t, end), id)
	testenv.ReceiveUntil(t, "a to run", r.entered, end)
	close(r.proceed[a])
	testenv.ReceiveUntil(t, "a's attempt", r.started, end)
	if c := aexCommand(t, s, id); c.State != store.CommandRunning {
		t.Fatalf("the keeper item is %s when a's attempt starts, want running", c.State)
	}
	testenv.SendUntil(t, "a's attempt to end", r.finish, struct{}{}, end)
	kw.end(id) <- exqEnd{}
	if res := waitAll(t, ch); res.err != nil {
		t.Fatal(res.err)
	}
}

func TestAgentExecutorStartsRequeuedAttemptOnlyAfterItsFirstRunIsHandled(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "h"})
	a, h := store.TaskID(g, "a"), store.TaskID(g, "h")
	// The attempt is of a task the run has not in flight, so it holds the awake assertion itself.
	exqStatus(t, s, a, store.TaskRunning, store.TaskVerified)
	r := aexNew(s, h)
	r.check = func(context.Context) (string, error) { return "", nil }
	r.notReady.Store(1)
	awake := &aexAwake{blocked: make(chan struct{}), released: make(chan struct{})}
	letGo := sync.OnceFunc(func() { close(awake.released) })
	defer letGo()
	p := &ssSleeper{}
	// A second slot is free while the first run's goroutine still holds its own.
	sch := &Scheduler{Store: s, MaxParallel: 2, MaxInFlight: 3, Desk: r.desk, RunTask: r.runTask, Sleep: p.sleep}
	ch, end := swsRunGoal(testenv.HangContext(t), sch, g, Options{Awake: awake})
	testenv.ReceiveUntil(t, "h to run", r.entered, end)
	_, errs := r.aexOutside(t, testenv.HangContext(t), a, end)
	testenv.ReceiveUntil(t, "the attempt that was not ready to return", awake.blocked, end)
	p.ssAwaitWaits(t, 2, end) // a whole poll in between
	cmds := aexCommands(t, s, a)
	if len(cmds) != 1 || cmds[0].State != store.CommandQueued {
		t.Fatalf("commands %+v before the end of the first run is handled, want one queued", cmds)
	}
	letGo()
	testenv.ReceiveUntil(t, "the attempt", r.started, end)
	testenv.SendUntil(t, "the attempt to end", r.finish, struct{}{}, end)
	if err := testenv.ReceiveUntil(t, "the attempt's result", errs, end); err != nil {
		t.Fatal(err)
	}
	close(r.proceed[h])
	testenv.ReceiveUntil(t, "h's attempt", r.started, end)
	testenv.SendUntil(t, "h's attempt to end", r.finish, struct{}{}, end)
	if res := wait(t, ch); res.err != nil || res.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v", res.res, res.err)
	}
	if c := aexCommand(t, s, cmds[0].ID); c.State != store.CommandDone {
		t.Fatalf("the command is %s, want done", c.State)
	}
	if st, en := aexEvents(t, s, "command-started", a), aexEvents(t, s, "command-ended", a); st != 2 || en != 1 {
		t.Fatalf("%d started and %d ended events, want 2 and 1", st, en)
	}
}

func TestAgentExecutorLeavesQueuedAttemptQueuedWhenTheRunEnds(t *testing.T) {
	t.Parallel()
	for _, fails := range []bool{false, true} {
		name := "interrupted"
		if fails {
			name = "failed"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, g := newGoal(t, task{id: "a"})
			a := store.TaskID(g, "a")
			r := aexNew(s, a)
			r.check = func(context.Context) (string, error) { return "no budget", nil }
			var fail atomic.Bool
			boom := errors.New("boom")
			sch := &Scheduler{Store: s, MaxParallel: 1, Desk: r.desk, RunTask: r.runTask, Sleep: pollSleep}
			ctx, cancel := context.WithCancel(testenv.HangContext(t))
			defer cancel()
			ch, end := swsRunAll(ctx, sch, RunOptions{Goal: g, TakeGoals: func(context.Context) ([]string, error) {
				if fail.Load() {
					return nil, boom
				}
				return nil, nil
			}})
			testenv.ReceiveUntil(t, "a to run", r.entered, end)
			close(r.proceed[a])
			var cmd store.Command
			testenv.EventuallyUntil(t, "a's attempt to be queued", func() bool {
				cmds := aexCommands(t, s, a)
				if len(cmds) == 1 {
					cmd = cmds[0]
				}
				return len(cmds) == 1
			}, end)
			aexAwaitNote(t, s, cmd.ID, "no budget", end)
			if fails {
				fail.Store(true)
			} else {
				cancel()
			}
			if res := testenv.Receive(t, "the run to end", ch); errors.Is(res.err, boom) != fails {
				t.Fatalf("Run returned %v", res.err)
			}
			if c := aexCommand(t, s, cmd.ID); c.State != store.CommandQueued || len(r.started) != 0 {
				t.Fatalf("the attempt is %s with %d started, want queued and none", c.State, len(r.started))
			}
		})
	}
}

func TestAgentExecutorLeavesTheDeskItWasGivenOpenAndUnpaused(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "k"})
	a, k := store.TaskID(g, "a"), store.TaskID(g, "k")
	exqStatus(t, s, a, store.TaskRunning, store.TaskVerified)
	r := aexNew(s, k)
	sch := &Scheduler{Store: s, MaxParallel: 1, Desk: r.desk, RunTask: r.runTask, Sleep: pollSleep}
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	ch, end := swsRunGoal(ctx, sch, g, Options{})
	testenv.ReceiveUntil(t, "k to run", r.entered, end)
	r.desk.Pause("claude") // as an attempt whose login expired does
	cancel()
	wait(t, ch)
	if r.desk.Paused("claude") {
		t.Error("the runner is still paused after the run")
	}
	// An attempt left at the desk after the run waits for what starts the commands next.
	cmd, errs := r.aexOutside(t, testenv.HangContext(t), a, testenv.End{})
	r.desk.Close(errors.New("the process ends"))
	if err := testenv.Receive(t, "the attempt's result", errs); err == nil {
		t.Error("the attempt returned no error, want one that it did not start")
	}
	if c := aexCommand(t, s, cmd.ID); c.State != store.CommandQueued {
		t.Errorf("the attempt is %s, want queued", c.State)
	}
}

func TestAgentExecutorStartsAttemptOfAKeeperPassWhileMaxInFlightIsReached(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "k"})
	a, k := store.TaskID(g, "a"), store.TaskID(g, "k")
	exqStatus(t, s, k, store.TaskRunning, store.TaskVerified)
	r := aexNew(s, a)
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 1, Desk: r.desk, RunTask: r.runTask, Sleep: pollSleep}
	ch, end := swsRunGoal(testenv.HangContext(t), sch, g, Options{})
	// a holds the only place in flight and no slot, as in its gate.
	testenv.ReceiveUntil(t, "a to run", r.entered, end)
	// Not aexOutside: nothing holds k's attempt back, so the run may take it from the desk at once.
	errs := make(chan error, 1)
	ctx := testenv.HangContext(t)
	go func() { errs <- r.attempt(ctx, k) }()
	if id := testenv.ReceiveUntil(t, "the attempt", r.started, end); id != k {
		t.Fatalf("the attempt of %s started, want that of %s", id, k)
	}
	testenv.SendUntil(t, "the attempt to end", r.finish, struct{}{}, end)
	if err := testenv.ReceiveUntil(t, "the attempt's result", errs, end); err != nil {
		t.Fatal(err)
	}
	close(r.proceed[a])
	testenv.ReceiveUntil(t, "a's attempt", r.started, end)
	testenv.SendUntil(t, "a's attempt to end", r.finish, struct{}{}, end)
	if res := wait(t, ch); res.err != nil || res.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v", res.res, res.err)
	}
}
