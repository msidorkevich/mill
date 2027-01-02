package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// cfaCommands is a RunOptions.Commands that claims by kind and runs a command as the keeper
// runs a fixer: the task is set running and its fix and verify attempts are agent commands.
type cfaCommands struct {
	s        *store.Store
	claimer  store.Claimer
	started  chan store.Command // the commands whose run began
	attempts chan string        // "<role> <task>" of the attempts whose agent began
	ends     chan agentcmd.End  // ends one running attempt each
}

func cfaNew(s *store.Store) *cfaCommands {
	return &cfaCommands{s: s, claimer: store.NewClaimer("run"), started: make(chan store.Command, 10),
		attempts: make(chan string, 10), ends: make(chan agentcmd.End, 10)}
}

func (k *cfaCommands) Claim(ctx context.Context) (store.Command, bool, error) {
	return k.s.ClaimCommand(ctx, k.claimer, kwAt)
}

func (k *cfaCommands) ClaimKinds(ctx context.Context, f store.ClaimFilter, _ bool) (store.Command, bool, error) {
	return k.s.ClaimCommand(ctx, k.claimer, kwAt, f)
}

func (k *cfaCommands) Run(ctx context.Context, w store.Command) error {
	k.started <- w
	bg := context.WithoutCancel(ctx)
	if err := k.s.StartRun(bg, w.TaskID, store.PhasePrepare, true); err != nil {
		return err
	}
	for _, role := range []string{"fix", "verify"} {
		if err := k.attempt(ctx, w.TaskID, role); err != nil {
			return errors.Join(err, k.s.EndFixerRun(bg, w.TaskID, store.TaskBlocked, "", err.Error()))
		}
	}
	return k.s.EndFixerRun(bg, w.TaskID, store.TaskVerified, "", "")
}

// attempt runs one attempt of task id on runner fake as an agent command.
func (k *cfaCommands) attempt(ctx context.Context, id, role string) error {
	var end agentcmd.End
	err := agentcmd.Run(ctx, agentcmd.Deps{Store: k.s, Poll: time.Millisecond}, agentcmd.Input{Task: id, Attempt: 2, Role: role}, 0, "test",
		agentcmd.Job{Runner: "fake", Run: func(ctx context.Context) (agentcmd.End, error) {
			k.attempts <- role + " " + id
			select {
			case end = <-k.ends:
				return end, nil
			case <-ctx.Done():
				return agentcmd.End{}, ctx.Err()
			}
		}})
	if err == nil && end.State == store.CommandFailed {
		err = fmt.Errorf("the %s of %s ended: %s", role, id, end.Outcome)
	}
	return err
}

// cfaStart returns once command id runs.
func (k *cfaCommands) cfaStart(t *testing.T, id int64, end testenv.End) {
	t.Helper()
	if w := testenv.ReceiveUntil(t, "a command to start", k.started, end); w.ID != id {
		t.Fatalf("started command %d (%s on %s), want %d", w.ID, w.Kind, w.TaskID, id)
	}
}

// cfaAttempt returns once the agent of attempt want runs.
func (k *cfaCommands) cfaAttempt(t *testing.T, want string, end testenv.End) {
	t.Helper()
	if got := testenv.ReceiveUntil(t, "the attempt "+want, k.attempts, end); got != want {
		t.Fatalf("attempt %q started, want %q", got, want)
	}
}

// cfaQueued waits until task id has one queued attempt whose job waits at desk and returns its
// command.
func cfaQueued(t *testing.T, s *store.Store, desk *agentcmd.Desk, id string, end testenv.End) store.Command {
	t.Helper()
	var cmd store.Command
	testenv.EventuallyUntil(t, "an attempt of "+id+" to wait at the desk", func() bool {
		cmds := aexCommands(t, s, id)
		if len(cmds) != 1 || cmds[0].State != store.CommandQueued {
			return false
		}
		cmd = cmds[0]
		_, ok := desk.Job(cmd.ID)
		return ok
	}, end)
	return cmd
}

// cfaGoal stores a goal of a published task k and the given tasks.
func cfaGoal(t *testing.T, tasks ...task) (s *store.Store, g, k string) {
	t.Helper()
	s, g = newGoal(t, append([]task{{id: "k"}}, tasks...)...)
	k = store.TaskID(g, "k")
	exqStatus(t, s, k, store.TaskRunning, store.TaskVerified, store.TaskPublished)
	return s, g, k
}

var cfaDone = agentcmd.End{State: store.CommandDone}

func TestCIFixAttemptsRunToTheEndWithOneAgentSlotAndOneUnitInFlight(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{store.CommandCIFix, store.CommandRetryHeld} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			s, g, k := cfaGoal(t)
			id := kwQueue(t, s, kind, k)
			kw := cfaNew(s)
			slots := NewAgentSlots(1)
			sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 1, Slots: slots, RunTask: newFake(s).run, Sleep: pollSleep}
			ch, end := swsRunAll(testenv.HangContext(t), sch, RunOptions{Goal: g, Commands: kw})

			kw.cfaStart(t, id, end)
			for _, role := range []string{"fix ", "verify "} {
				kw.cfaAttempt(t, role+k, end)
				if n := slots.a.heldCount(); n != 1 {
					t.Fatalf("%d agent slots are held while the %sattempt runs, want its own", n, role)
				}
				kw.ends <- cfaDone
			}
			if r := waitAll(t, ch); r.err != nil {
				t.Fatal(r.err)
			}
			if got := kwItem(t, s, id); got.State != store.CommandDone {
				t.Fatalf("%s command = %s %q, want done", kind, got.State, got.Outcome)
			}
			if !slots.Free() {
				t.Fatal("no agent slot is free after the run")
			}
		})
	}
}

func TestCIFixAttemptsWaitForASlotWhileTheirCommandRuns(t *testing.T) {
	t.Parallel()
	s, g, k := cfaGoal(t, task{id: "h"})
	h := store.TaskID(g, "h")
	f := newFake(s, h)
	kw := cfaNew(s)
	desk, p := agentcmd.NewDesk(), &ssSleeper{}
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 2, Desk: desk, RunTask: f.run, Sleep: p.sleep}
	ch, end := swsRunAll(testenv.HangContext(t), sch, RunOptions{Goal: g, Commands: kw})
	f.waitStartUntil(t, end)

	// h holds the only agent slot.
	id := kwQueue(t, s, store.CommandCIFix, k)
	kw.cfaStart(t, id, end)
	cfaQueued(t, s, desk, k, end)
	p.ssAwaitWaits(t, 3, end)
	if got := kwItem(t, s, id); got.State != store.CommandRunning || len(kw.attempts) != 0 {
		t.Fatalf("ci-fix command = %s with %d attempts started while h holds the slot, want running and none", got.State, len(kw.attempts))
	}
	f.release[h] <- store.TaskVerified
	kw.cfaAttempt(t, "fix "+k, end)
	kw.ends <- cfaDone
	kw.cfaAttempt(t, "verify "+k, end)
	kw.ends <- cfaDone
	waitAll(t, ch)
	if got := kwItem(t, s, id); got.State != store.CommandDone {
		t.Fatalf("ci-fix command = %s %q, want done", got.State, got.Outcome)
	}
}

func TestCIFixAttemptsTakeTheFreedSlotBeforeAnOlderAttemptOfAPendingTask(t *testing.T) {
	t.Parallel()
	s, g, k := cfaGoal(t, task{id: "h"}, task{id: "old"})
	h, old := store.TaskID(g, "h"), store.TaskID(g, "old")
	f := newFake(s, h, old)
	kw := cfaNew(s)
	desk, p := agentcmd.NewDesk(), &ssSleeper{}
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 3, Desk: desk, RunTask: f.run, Sleep: p.sleep}
	ch, end := swsRunAll(testenv.HangContext(t), sch, RunOptions{Goal: g, Commands: kw})
	// Whichever of the two tasks starts first holds the only slot; the other one's attempt waits.
	first := f.waitStartUntil(t, end)
	second := steOther(first, h, old)
	older := cfaQueued(t, s, desk, second, end)

	id := kwQueue(t, s, store.CommandCIFix, k)
	kw.cfaStart(t, id, end)
	fix := cfaQueued(t, s, desk, k, end)
	if older.ID >= fix.ID {
		t.Fatalf("attempts %d and %d, want the pending task's queued first", older.ID, fix.ID)
	}
	// The fixer set its task running, so its status no longer says that it is published.
	if got := status(t, s, k).Status; got != store.TaskRunning {
		t.Fatalf("k = %s while its fixer runs, want running", got)
	}
	// A poll that began before the fix was queued may take the older attempt: it ends first.
	p.ssAwaitWaits(t, 2, end)
	f.release[first] <- store.TaskVerified
	kw.cfaAttempt(t, "fix "+k, end)
	if c := aexCommand(t, s, older.ID); c.State != store.CommandQueued {
		t.Fatalf("the older attempt is %s while the fix runs, want queued", c.State)
	}
	f.release[second] <- store.TaskVerified
	kw.ends <- cfaDone
	kw.ends <- cfaDone
	waitAll(t, ch)
	if got := kwItem(t, s, id); got.State != store.CommandDone {
		t.Fatalf("ci-fix command = %s %q, want done", got.State, got.Outcome)
	}
}

func TestCIFixAttemptsOfATaskSentBackTakeTheFreedSlotBeforeAnOlderAttemptOfAPendingTask(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "h"}, task{id: "old"}, task{id: "fix", deps: []string{"d"}}, task{id: "d"})
	h, old, fix, d := store.TaskID(g, "h"), store.TaskID(g, "old"), store.TaskID(g, "fix"), store.TaskID(g, "d")
	// fix was published before its CI failure sent it back to pending.
	if err := s.SaveBranch(context.Background(), store.Branch{TaskID: fix, Name: "mill/" + fix, HeadSHA: "h1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBranchPublished(context.Background(), fix, "review/"+fix, "p1"); err != nil {
		t.Fatal(err)
	}
	exqStatus(t, s, d, store.TaskRunning)
	f := newFake(s, h, old, fix)
	desk, p := agentcmd.NewDesk(), &ssSleeper{}
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 3, Desk: desk, RunTask: f.run, Sleep: p.sleep}
	ch, end := swsRunAll(testenv.HangContext(t), sch, RunOptions{Goal: g})
	first := f.waitStartUntil(t, end)
	second := steOther(first, h, old)
	older := cfaQueued(t, s, desk, second, end)

	exqStatus(t, s, d, store.TaskVerified) // fix is ready only now: its attempt is the newer one
	if c := cfaQueued(t, s, desk, fix, end); older.ID >= c.ID {
		t.Fatalf("attempts %d and %d, want the pending task's queued first", older.ID, c.ID)
	}
	p.ssAwaitWaits(t, 2, end)
	for _, id := range []string{first, fix, second} {
		if id != first {
			if got := f.waitStartUntil(t, end); got != id {
				t.Fatalf("attempt of %s started, want %s", got, id)
			}
		}
		f.release[id] <- store.TaskVerified
	}
	waitAll(t, ch)
}

func TestCIFixAttemptsWaitingForASlotAreNoWaitOfAReadyTask(t *testing.T) {
	t.Parallel()
	s, g, k := cfaGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	id := kwQueue(t, s, store.CommandCIFix, k)
	f := newFake(s)
	kw := cfaNew(s)
	desk, slots, p := agentcmd.NewDesk(), NewAgentSlots(1), &ssSleeper{}
	release, ok := slots.TryTake()
	if !ok {
		t.Fatal("TryTake on fresh agent slots failed")
	}
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 2, Slots: slots, Desk: desk, RunTask: f.run, Sleep: p.sleep}
	ch, end := swsRunAll(testenv.HangContext(t), sch, RunOptions{Goal: g, Commands: kw})

	kw.cfaStart(t, id, end)
	cfaQueued(t, s, desk, k, end)
	// The command takes one unit in flight and leaves the other one: a task starts next to it.
	var started, waits string
	testenv.EventuallyUntil(t, "one task to start", func() bool {
		for _, t1 := range []string{a, b} {
			if status(t, s, t1).Status == store.TaskRunning {
				started, waits = t1, steOther(t1, a, b)
			}
		}
		return started != ""
	}, end)
	stwAwait(t, s, waits, store.Wait{Kind: store.WaitSlot, Ref: store.WaitSlotInFlight, Limit: 2}, "waiting: max_in_flight = 2 tasks started", end)
	p.ssAwaitWaits(t, 3, end)
	for _, id := range []string{a, b} {
		if w := stwWait(t, s, id); w.For == store.WaitForCIFix {
			t.Fatalf("wait of %s = %+v, want none for a CI fix", id, w)
		}
	}
	kw.ends <- cfaDone
	kw.ends <- cfaDone
	release()
	waitAll(t, ch)
	if got := kwItem(t, s, id); got.State != store.CommandDone {
		t.Fatalf("ci-fix command = %s %q, want done", got.State, got.Outcome)
	}
}

// cfaHeld runs a goal of k, k2 and the tasks a and h. a ends with outcome out on its first run,
// which holds or pauses runner fake, while h's agent runs; the ci-fix command on k returned is
// queued and started after that.
type cfaHeld struct {
	s        *store.Store
	f        *fake
	kw       *cfaCommands
	desk     *agentcmd.Desk
	logs     *syncBuf
	k, k2, h string
	item     int64
	ch       chan runAllResult
	end      testenv.End
}

func cfaHold(t *testing.T, out pipeline.Outcome, o Options) *cfaHeld {
	t.Helper()
	s, g, k := cfaGoal(t, task{id: "k2"}, task{id: "a"}, task{id: "h"})
	a := store.TaskID(g, "a")
	r := &cfaHeld{s: s, k: k, k2: store.TaskID(g, "k2"), h: store.TaskID(g, "h"), kw: cfaNew(s), desk: agentcmd.NewDesk(), logs: &syncBuf{}}
	exqStatus(t, s, r.k2, store.TaskRunning, store.TaskVerified, store.TaskPublished)
	r.f = newFake(s, r.h)
	aMayEnd, first := make(chan struct{}), true
	run := func(ctx context.Context, id string) (pipeline.Outcome, error) {
		if id != a || !first {
			return r.f.run(ctx, id)
		}
		first = false // a runs again only after this run of it has ended
		<-aMayEnd
		bg := context.WithoutCancel(ctx)
		if err := s.SetTaskStatus(bg, id, store.TaskRunning, "", ""); err != nil {
			return out, err
		}
		o := out
		o.Status, o.Reason = store.TaskBlocked, "runner held"
		return o, s.SetTaskStatus(bg, id, o.Status, "", o.Reason)
	}
	clock := &limitWaitClock{now: kwAt}
	sleep := func(ctx context.Context, d time.Duration) error {
		if err := pollSleep(ctx, d); err != nil {
			return err
		}
		return clock.Sleep(ctx, d)
	}
	sch := &Scheduler{Store: s, MaxParallel: 2, MaxInFlight: 4, Desk: r.desk, RunTask: run, Now: clock.Now, Sleep: sleep, Out: r.logs}
	r.ch, r.end = swsRunAll(testenv.HangContext(t), sch, RunOptions{Options: o, Goal: g, Commands: r.kw})
	if got := r.f.waitStartUntil(t, r.end); got != r.h {
		t.Fatalf("started %s, want %s", got, r.h)
	}
	close(aMayEnd)
	// The run gives up a's claim once it has recorded how a ended.
	testenv.EventuallyUntil(t, "a to end", func() bool {
		if status(t, s, a).Status != store.TaskBlocked {
			return false
		}
		c := store.NewClaimer("test")
		if s.ClaimTasks(context.Background(), c, []string{a}) != nil {
			return false
		}
		if err := s.ReleaseClaims(context.Background(), c, []string{a}); err != nil {
			t.Fatal(err)
		}
		return true
	}, r.end)
	r.item = kwQueue(t, s, store.CommandCIFix, k)
	r.kw.cfaStart(t, r.item, r.end)
	return r
}

func TestCIFixAttemptsOfALimitedRunnerStartAfterTheResetTheRunWaitsFor(t *testing.T) {
	t.Parallel()
	r := cfaHold(t, pipeline.Outcome{RateLimited: true, LimitRunner: "fake"}, Options{WaitOnLimit: true})
	cmd := cfaQueued(t, r.s, r.desk, r.k, r.end)
	aexAwaitNote(t, r.s, cmd.ID, "runner fake rate limited", r.end)
	if strings.Contains(r.logs.String(), "waiting until") {
		t.Fatalf("the run waits for the reset while h runs:\n%s", r.logs)
	}
	// Once only the held attempt is left, the run waits for the reset and starts it.
	r.f.release[r.h] <- store.TaskVerified
	r.kw.cfaAttempt(t, "fix "+cmd.TaskID, r.end)
	if !strings.Contains(r.logs.String(), "usage limit reached; waiting until") {
		t.Fatalf("the attempt started before the run waited for the reset:\n%s", r.logs)
	}
	r.kw.ends <- cfaDone
	r.kw.ends <- cfaDone
	if res := waitAll(t, r.ch); res.err != nil || res.res.Goals[0].Status != store.GoalDone {
		t.Fatalf("Run = %+v, %v; want the goal done\n%s", res.res, res.err, r.logs)
	}
	if got := kwItem(t, r.s, r.item); got.State != store.CommandDone {
		t.Fatalf("ci-fix command = %s %q, want done", got.State, got.Outcome)
	}
}

func TestCIFixAttemptsOfALimitedRunnerDoNotKeepARunThatDoesNotWaitForTheReset(t *testing.T) {
	t.Parallel()
	r := cfaHold(t, pipeline.Outcome{RateLimited: true, LimitRunner: "fake"}, Options{})
	cmd := cfaQueued(t, r.s, r.desk, r.k, r.end)
	aexAwaitNote(t, r.s, cmd.ID, "runner fake rate limited", r.end)
	if len(r.kw.attempts) != 0 {
		t.Fatal("the attempt started while its runner is limited and h runs")
	}
	// Once only the held attempt is left, it starts and meets the limit itself.
	r.f.release[r.h] <- store.TaskVerified
	r.kw.cfaAttempt(t, "fix "+cmd.TaskID, r.end)
	later := kwQueue(t, r.s, store.CommandCIFix, r.k2)
	r.kw.ends <- agentcmd.End{State: store.CommandFailed, Outcome: "rate limited"}
	if res := waitAll(t, r.ch); res.err != nil || res.res.Goals[0].Status != store.GoalBlocked {
		t.Fatalf("Run = %+v, %v; want the goal blocked\n%s", res.res, res.err, r.logs)
	}
	if got := kwItem(t, r.s, r.item); got.State != store.CommandFailed || !strings.Contains(got.Outcome, "rate limited") {
		t.Fatalf("ci-fix command = %s %q, want failed by the limit", got.State, got.Outcome)
	}
	if got := kwItem(t, r.s, later); got.State != store.CommandQueued {
		t.Fatalf("ci-fix command queued as the run ends = %s, want queued for a later run", got.State)
	}
}

func TestCIFixAttemptsOfALoggedOutRunnerAreRefused(t *testing.T) {
	t.Parallel()
	r := cfaHold(t, pipeline.Outcome{AuthExpired: true, AuthRunner: "fake"}, Options{})
	r.f.release[r.h] <- store.TaskVerified
	res := testenv.Receive(t, "the end of Run", r.ch)
	var ae *AuthError
	if !errors.As(res.err, &ae) {
		t.Fatalf("Run = %v, want an AuthError", res.err)
	}
	if got := kwItem(t, r.s, r.item); got.State != store.CommandFailed || len(r.kw.attempts) != 0 {
		t.Fatalf("ci-fix command = %s with %d attempts started, want failed and none", got.State, len(r.kw.attempts))
	}
}

func TestCIFixAttemptsThatFindTheLoginExpiredEndTheRunWithAnAuthError(t *testing.T) {
	t.Parallel()
	s, g, k := cfaGoal(t)
	kwQueue(t, s, store.CommandCIFix, k)
	kw := cfaNew(s)
	kw.ends <- agentcmd.End{State: store.CommandFailed, Outcome: "login expired", PauseRunner: "fake"}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: newFake(s).run, Sleep: pollSleep}
	ch, _ := swsRunAll(testenv.HangContext(t), sch, RunOptions{Goal: g, Commands: kw})
	var ae *AuthError
	if r := testenv.Receive(t, "the end of Run", ch); !errors.As(r.err, &ae) || ae.Runner != "fake" {
		t.Fatalf("Run = %v, want an AuthError of runner fake", r.err)
	}
}
