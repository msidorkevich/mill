package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// exqEnd is how an exqCommands run of a command ends: with err, or with ref as its result.
type exqEnd struct {
	err  error
	ref  string
	skip bool // skip the command (store.SkipCommand) and return ErrCommandSkipped
}

// exqCommands is a RunOptions.Commands that claims by kind (KindClaimer) and returns results
// (ResultRunner). Each run announces its command on started and ends as its own end channel
// says, or with the context's error.
type exqCommands struct {
	s       *store.Store
	claimer store.Claimer
	started chan store.Command
	mu      sync.Mutex
	ends    map[int64]chan exqEnd
}

func exqNew(s *store.Store) *exqCommands {
	return &exqCommands{s: s, claimer: store.NewClaimer("run"), started: make(chan store.Command, 10), ends: map[int64]chan exqEnd{}}
}

func (k *exqCommands) end(id int64) chan exqEnd {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.ends[id] == nil {
		k.ends[id] = make(chan exqEnd, 1)
	}
	return k.ends[id]
}

func (k *exqCommands) Claim(ctx context.Context) (store.Command, bool, error) {
	return k.s.ClaimCommand(ctx, k.claimer, kwAt)
}

func (k *exqCommands) ClaimKinds(ctx context.Context, f store.ClaimFilter, pending bool) (store.Command, bool, error) {
	if pending {
		return k.s.ClaimCommandPending(ctx, k.claimer, kwAt, f)
	}
	return k.s.ClaimCommand(ctx, k.claimer, kwAt, f)
}

func (k *exqCommands) Run(ctx context.Context, w store.Command) error {
	_, _, err := k.RunResult(ctx, w)
	return err
}

func (k *exqCommands) RunResult(ctx context.Context, w store.Command) (string, string, error) {
	k.started <- w
	select {
	case e := <-k.end(w.ID):
		if e.skip {
			if err := k.s.SkipCommand(context.WithoutCancel(ctx), w.ID, "nothing to do", kwAt); err != nil {
				return "", "", err
			}
			return "", "", fmt.Errorf("gate on %s: %w", w.TaskID, ErrCommandSkipped)
		}
		return "", e.ref, e.err
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
}

// exqStart returns the next command started.
func (k *exqCommands) exqStart(t *testing.T, end testenv.End) store.Command {
	t.Helper()
	return testenv.ReceiveUntil(t, "a command to start", k.started, end)
}

// exqStatus sets task id to each status in turn.
func exqStatus(t *testing.T, s *store.Store, id string, statuses ...string) {
	t.Helper()
	for _, st := range statuses {
		if err := s.SetTaskStatus(context.Background(), id, st, "", ""); err != nil {
			t.Fatal(err)
		}
	}
}

// exqGoal stores a goal with verified tasks k and k2 and a task h the fake holds until
// released (it keeps the run going), and returns the store, the goal and the fake.
func exqGoal(t *testing.T, tasks ...task) (*store.Store, string, *fake) {
	t.Helper()
	s, g := newGoal(t, append([]task{{id: "k"}, {id: "k2"}, {id: "h"}}, tasks...)...)
	for _, id := range []string{"k", "k2"} {
		exqStatus(t, s, store.TaskID(g, id), store.TaskRunning, store.TaskVerified)
	}
	return s, g, newFake(s, store.TaskID(g, "h"))
}

// exqWant fails unless w is the command id.
func exqWant(t *testing.T, w store.Command, id int64) {
	t.Helper()
	if w.ID != id {
		t.Fatalf("started command %d (%s on %s), want %d", w.ID, w.Kind, w.TaskID, id)
	}
}

func TestQueuedGateOfPublishedTaskStartsBeforeNewTaskGate(t *testing.T) {
	t.Parallel()
	s, g, f := exqGoal(t, task{id: "p"}, task{id: "n", deps: []string{"h"}})
	k, p, n, h := store.TaskID(g, "k"), store.TaskID(g, "p"), store.TaskID(g, "n"), store.TaskID(g, "h")
	exqStatus(t, s, p, store.TaskRunning, store.TaskVerified, store.TaskPublished)
	kw := exqNew(s)
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 4, MaxParallelGates: 1, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunAll(context.Background(), sch, RunOptions{Goal: g, Commands: kw})

	first := kwQueue(t, s, store.CommandGate, k)
	exqWant(t, kw.exqStart(t, ended), first)
	// The only gate slot is held by k's gate: n's gate (queued first) and p's gate wait.
	newGate := kwQueue(t, s, store.CommandGate, n)
	pubGate := kwQueue(t, s, store.CommandGate, p)
	kw.end(first) <- exqEnd{}
	exqWant(t, kw.exqStart(t, ended), pubGate)
	if got := kwItem(t, s, newGate); got.State != store.CommandQueued {
		t.Fatalf("new task's gate = %s while the published task's gate runs, want queued", got.State)
	}
	kw.end(pubGate) <- exqEnd{}
	exqWant(t, kw.exqStart(t, ended), newGate)
	kw.end(newGate) <- exqEnd{}
	f.release[h] <- store.TaskVerified
	waitAll(t, ch)
}

func TestGateCommandStartsWhileEveryAgentSlotIsBusy(t *testing.T) {
	t.Parallel()
	s, g, f := exqGoal(t)
	k, h := store.TaskID(g, "k"), store.TaskID(g, "h")
	kw := exqNew(s)
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 3, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunAll(context.Background(), sch, RunOptions{Goal: g, Commands: kw})

	if got := f.waitStartUntil(t, ended); got != h {
		t.Fatalf("started %s, want %s", got, h)
	}
	// h holds the only agent slot.
	gate := kwQueue(t, s, store.CommandGate, k)
	exqWant(t, kw.exqStart(t, ended), gate)
	kw.end(gate) <- exqEnd{}
	f.release[h] <- store.TaskVerified
	waitAll(t, ch)
}

// exqHoldGateSlots takes n gate slots of max n outside the run, as other gates would.
func exqHoldGateSlots(t *testing.T, s *store.Store, n int) []func() error {
	t.Helper()
	var rels []func() error
	for i := range n {
		rel, ok, err := s.TryGateSlot(context.Background(), store.GateHolder{TaskID: fmt.Sprintf("outside-%d", i), PID: os.Getpid()}, n)
		if err != nil || !ok {
			t.Fatalf("take gate slot %d: ok %v, %v", i, ok, err)
		}
		rels = append(rels, rel)
	}
	return rels
}

func TestCIFixCommandStartsWhileEveryGateSlotIsBusy(t *testing.T) {
	t.Parallel()
	s, g, f := exqGoal(t)
	k, k2, h := store.TaskID(g, "k"), store.TaskID(g, "k2"), store.TaskID(g, "h")
	rels := exqHoldGateSlots(t, s, 1)
	gate := kwQueue(t, s, store.CommandGate, k2)
	kw := exqNew(s)
	sch := &Scheduler{Store: s, MaxParallel: 2, MaxInFlight: 3, MaxParallelGates: 1, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunAll(context.Background(), sch, RunOptions{Goal: g, Commands: kw})

	fix := kwQueue(t, s, store.CommandCIFix, k)
	exqWant(t, kw.exqStart(t, ended), fix)
	if got := kwItem(t, s, gate); got.State != store.CommandQueued {
		t.Fatalf("gate command = %s while every gate slot is held, want queued", got.State)
	}
	if err := rels[0](); err != nil {
		t.Fatal(err)
	}
	// The ci-fix command still runs: the gate command takes the freed gate slot meanwhile.
	exqWant(t, kw.exqStart(t, ended), gate)
	kw.end(gate) <- exqEnd{}
	kw.end(fix) <- exqEnd{}
	f.release[h] <- store.TaskVerified
	waitAll(t, ch)
}

func TestTwoGateCommandsRunAtOnceWithTwoGateSlots(t *testing.T) {
	t.Parallel()
	s, g, f := exqGoal(t)
	k, k2, h := store.TaskID(g, "k"), store.TaskID(g, "k2"), store.TaskID(g, "h")
	a := kwQueue(t, s, store.CommandGate, k)
	b := kwQueue(t, s, store.CommandGate, k2)
	kw := exqNew(s)
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 3, MaxParallelGates: 2, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunAll(context.Background(), sch, RunOptions{Goal: g, Commands: kw})

	// Both start before either is let end.
	got := map[int64]bool{kw.exqStart(t, ended).ID: true, kw.exqStart(t, ended).ID: true}
	if !got[a] || !got[b] {
		t.Fatalf("started %v, want both gate commands %d and %d", got, a, b)
	}
	kw.end(a) <- exqEnd{}
	kw.end(b) <- exqEnd{}
	f.release[h] <- store.TaskVerified
	waitAll(t, ch)
}

func TestOwnGateCommandOfRunningTaskTakesNoInFlightUnit(t *testing.T) {
	t.Parallel()
	s, g, f := exqGoal(t)
	h := store.TaskID(g, "h")
	kw := exqNew(s)
	// Live limits make the run poll even when it is full, as it does when h's agent gives
	// back its slot to wait for its gate.
	limits := func() (int, int, int) { return 1, 1, 1 }
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 1, Limits: limits, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunAll(context.Background(), sch, RunOptions{Goal: g, Commands: kw})

	if got := f.waitStartUntil(t, ended); got != h {
		t.Fatalf("started %s, want %s", got, h)
	}
	// h fills max_in_flight 1; its own gate starts anyway.
	gate := kwQueue(t, s, store.CommandGate, h)
	exqWant(t, kw.exqStart(t, ended), gate)
	kw.end(gate) <- exqEnd{}
	testenv.EventuallyUntil(t, "h's gate to be recorded done", func() bool {
		return kwItem(t, s, gate).State == store.CommandDone
	}, ended)
	f.release[h] <- store.TaskVerified
	waitAll(t, ch)
}

// exqDoneFailedSkipped runs three gate commands, on k, k2 and h, one after the other with
// max_parallel_gates 1: the first ends done with a result, the second failed, the third
// skipped. Each starts only once the one before released the slot; the test returns once
// the run ended and the slot is free again.
func exqDoneFailedSkipped(t *testing.T) (*store.Store, [3]int64) {
	t.Helper()
	s, g, f := exqGoal(t)
	h := store.TaskID(g, "h")
	var ids [3]int64
	for i, id := range []string{"k", "k2", "h"} {
		ids[i] = kwQueue(t, s, store.CommandGate, store.TaskID(g, id))
	}
	kw := exqNew(s)
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 4, MaxParallelGates: 1, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunAll(context.Background(), sch, RunOptions{Goal: g, Commands: kw})

	exqWant(t, kw.exqStart(t, ended), ids[0])
	kw.end(ids[0]) <- exqEnd{ref: "runs/gate-k"}
	exqWant(t, kw.exqStart(t, ended), ids[1])
	kw.end(ids[1]) <- exqEnd{err: fmt.Errorf("gate failed")}
	exqWant(t, kw.exqStart(t, ended), ids[2])
	kw.end(ids[2]) <- exqEnd{skip: true}
	testenv.EventuallyUntil(t, "the skipped gate command to give its gate slot back", func() bool {
		rel, ok, err := s.TryGateSlot(context.Background(), store.GateHolder{TaskID: "probe", PID: os.Getpid()}, 1)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			if err := rel(); err != nil {
				t.Fatal(err)
			}
		}
		return ok
	}, ended)
	f.release[h] <- store.TaskVerified
	waitAll(t, ch)
	return s, ids
}

func TestGateSlotIsReleasedWhenItsCommandEndsDoneFailedOrSkipped(t *testing.T) {
	t.Parallel()
	s, ids := exqDoneFailedSkipped(t)
	for i, want := range []string{store.CommandDone, store.CommandFailed, store.CommandSkipped} {
		if got := kwItem(t, s, ids[i]); got.State != want {
			t.Fatalf("command %d = %s, want %s", ids[i], got.State, want)
		}
	}
}

func TestCommandStartedAndEndedEventsAreAppendedOncePerCommand(t *testing.T) {
	t.Parallel()
	s, ids := exqDoneFailedSkipped(t)
	evs, err := s.Events(context.Background(), 0, 10000)
	if err != nil {
		t.Fatal(err)
	}
	started := map[string]int{}
	ended := map[string]map[string]string{}
	endedN := map[string]int{}
	for _, ev := range evs {
		if ev.Kind != "command-started" && ev.Kind != "command-ended" {
			continue
		}
		var d map[string]string
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatalf("event %s data %s: %v", ev.Kind, ev.Data, err)
		}
		if d["kind"] == store.CommandAgent {
			continue // the attempts of the run's tasks
		}
		if d["kind"] != store.CommandGate || d["key"] == "" || d["task"] != ev.TaskID {
			t.Fatalf("event %s data %v, want kind gate, a key and task %s", ev.Kind, d, ev.TaskID)
		}
		if ev.Kind == "command-started" {
			if d["holder"] == "" {
				t.Fatalf("command-started %v has no holder", d)
			}
			started[ev.TaskID]++
			continue
		}
		ended[ev.TaskID] = d
		endedN[ev.TaskID]++
	}
	want := []struct{ status, outcome, ref string }{
		{store.CommandDone, "", "runs/gate-k"},
		{store.CommandFailed, "gate failed", ""},
		{store.CommandSkipped, "nothing to do", ""},
	}
	if len(started) != 3 || len(ended) != 3 {
		t.Fatalf("started events per task %v, ended %v, want 3 tasks each", started, endedN)
	}
	for i, id := range ids {
		w, err := s.CommandByID(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		d := ended[w.TaskID]
		if started[w.TaskID] != 1 || endedN[w.TaskID] != 1 {
			t.Fatalf("command %d: %d started and %d ended events, want 1 each", id, started[w.TaskID], endedN[w.TaskID])
		}
		if d["status"] != want[i].status || d["outcome"] != want[i].outcome || d["result_ref"] != want[i].ref {
			t.Fatalf("command-ended of %d = %v, want status %s, outcome %q, result_ref %q", id, d, want[i].status, want[i].outcome, want[i].ref)
		}
	}
}

func TestGateAKeeperItemWaitsForStartsWhenMaxInFlightIsReached(t *testing.T) {
	t.Parallel()
	s, g, _ := exqGoal(t)
	k := store.TaskID(g, "k")
	exqStatus(t, s, store.TaskID(g, "h"), store.TaskRunning, store.TaskVerified)
	kw := exqNew(s)
	item := kwQueue(t, s, store.CommandRetryHeld, k)
	limits := func() (int, int, int) { return 1, 1, 1 }
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 1, Limits: limits, Sleep: pollSleep}
	ch, ended := swsRunAll(context.Background(), sch, RunOptions{Commands: kw})

	exqWant(t, kw.exqStart(t, ended), item)
	// The item fills max_in_flight 1 and waits for the gate of k2, a dependent it publishes: that
	// gate starts anyway.
	gate, _, err := s.QueueCommand(context.Background(), store.QueueSpec{Kind: store.CommandGate, TaskID: store.TaskID(g, "k2"), Priority: 1}, kwAt)
	if err != nil {
		t.Fatal(err)
	}
	exqWant(t, kw.exqStart(t, ended), gate)
	kw.end(gate) <- exqEnd{}
	testenv.EventuallyUntil(t, "k2's gate to be recorded done", func() bool {
		return kwItem(t, s, gate).State == store.CommandDone
	}, ended)
	kw.end(item) <- exqEnd{}
	waitAll(t, ch)
}
