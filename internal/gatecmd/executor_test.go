package gatecmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// startExecutor runs an Executor of e with max gate slots until the returned cancel is
// called. Its Run's error arrives on errc, and end closes when Run returns.
func (e *env) startExecutor(t *testing.T, c store.Claimer, max int) (cancel context.CancelFunc, errc <-chan error, end testenv.End) {
	t.Helper()
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	ch := make(chan error, 1)
	done := make(chan struct{})
	x := &Executor{Deps: e.d, Claimer: c, Poll: time.Millisecond, MaxGates: func() int { return max }}
	go func() {
		defer close(done)
		ch <- x.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return cancel, ch, testenv.End{What: "the executor's Run returned", C: done}
}

// queue queues a gate command of in with priority at e.clock plus after and returns its id.
func (e *env) queue(t *testing.T, in Input, priority int, after time.Duration) int64 {
	t.Helper()
	id, err := Queue(context.Background(), e.s, in, priority, "test", e.clock.Add(after))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// state reads the state of command id.
func (e *env) state(t *testing.T, id int64) string {
	t.Helper()
	c, err := e.s.CommandByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return c.State
}

// waitState waits until command id is in state.
func (e *env) waitState(t *testing.T, id int64, state string, end testenv.End) {
	t.Helper()
	testenv.EventuallyUntil(t, "gate command to be "+state, func() bool { return e.state(t, id) == state }, end)
}

// barrierCmd is a gate command that appends "start-name" to logFile, waits until the file
// release exists in dir, then appends "end-name".
func barrierCmd(dir, logFile, name, release string) string {
	return "echo start-" + name + " >> " + testenv.Quote(logFile) + "; " +
		testenv.WaitForFileUntilGoneScript(dir, release) + "; echo end-" + name + " >> " + testenv.Quote(logFile)
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(b))
}

func release(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestExecutorRunsQueuedGateCommandsToDoneAndFailed(t *testing.T) {
	t.Parallel()
	e := setup(t)
	pass, _ := e.gateCmd(t, 0)
	red, _ := e.gateCmd(t, 3)
	passID := e.queue(t, e.input(t, pass), 0, 0)
	redID := e.queue(t, e.input(t, red), 0, 0)

	cancel, errc, end := e.startExecutor(t, store.NewClaimer("test"), 2)
	e.waitState(t, passID, store.CommandDone, end)
	e.waitState(t, redID, store.CommandFailed, end)

	for _, id := range []int64{passID, redID} {
		c, err := e.s.CommandByID(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if c.ResultRef == "" {
			t.Fatalf("command %d ended %s with no result file", id, c.State)
		}
		if _, err := os.Stat(c.ResultRef); err != nil {
			t.Fatalf("result file of command %d: %v", id, err)
		}
	}
	cancel()
	if err := testenv.Receive(t, "the executor's Run to return", errc); err != nil {
		t.Fatalf("Run = %v; want nil after cancel", err)
	}
}

func TestExecutorRunsAtMostMaxGatesAndPriorityFirst(t *testing.T) {
	t.Parallel()
	e := setup(t)
	dir := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "log")
	first := e.queue(t, e.input(t, barrierCmd(dir, logFile, "first", "go-first")), 0, 0)

	_, _, end := e.startExecutor(t, store.NewClaimer("test"), 1)
	testenv.EventuallyUntil(t, "the first gate to start", func() bool {
		l := readLines(t, logFile)
		return len(l) > 0 && l[0] == "start-first"
	}, end)

	// An older priority-0 command and a newer priority-1 command wait for the only slot.
	old := e.queue(t, e.input(t, barrierCmd(dir, logFile, "old", "go-old")), 0, 0)
	urgent := e.queue(t, e.input(t, barrierCmd(dir, logFile, "urgent", "go-urgent")), 1, time.Minute)
	if s := e.state(t, old); s != store.CommandQueued {
		t.Fatalf("old command is %s while the only slot is held; want queued", s)
	}
	if s := e.state(t, urgent); s != store.CommandQueued {
		t.Fatalf("urgent command is %s while the only slot is held; want queued", s)
	}

	release(t, dir, "go-old")
	release(t, dir, "go-urgent")
	release(t, dir, "go-first")
	e.waitState(t, first, store.CommandDone, end)
	e.waitState(t, urgent, store.CommandDone, end)
	e.waitState(t, old, store.CommandDone, end)

	got := strings.Join(readLines(t, logFile), " ")
	want := "start-first end-first start-urgent end-urgent start-old end-old"
	if got != want {
		t.Fatalf("gate log = %q; want %q (one at a time, priority 1 first)", got, want)
	}
}

func TestExecutorRunsTwoGatesAtOnceUnderMaxTwo(t *testing.T) {
	t.Parallel()
	e := setup(t)
	dir := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "log")
	// Repository commands: the store runs one command of a task at a time.
	repo := func(name string) Input {
		in := e.input(t, barrierCmd(dir, logFile, name, "go"))
		in.TaskID = ""
		return in
	}
	a := e.queue(t, repo("a"), 0, 0)
	b := e.queue(t, repo("b"), 0, 0)
	c := e.queue(t, repo("c"), 0, 0)

	_, _, end := e.startExecutor(t, store.NewClaimer("test"), 2)
	testenv.EventuallyUntil(t, "two gates to start", func() bool { return len(readLines(t, logFile)) == 2 }, end)
	if s := e.state(t, c); s != store.CommandQueued {
		t.Fatalf("third command is %s while both slots are held; want queued", s)
	}
	release(t, dir, "go")
	for _, id := range []int64{a, b, c} {
		e.waitState(t, id, store.CommandDone, end)
	}
	running := 0
	for _, l := range readLines(t, logFile) {
		if strings.HasPrefix(l, "start-") {
			running++
		} else {
			running--
		}
		if running > 2 {
			t.Fatalf("more than 2 gates ran at once: %v", readLines(t, logFile))
		}
	}
}

func TestExecutorLeavesCommandsOfOtherKindsQueued(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t)
	var others []int64
	for _, kind := range []string{store.CommandCIFix, store.CommandRetryHeld} {
		id, _, err := e.s.QueueCommand(ctx, store.QueueSpec{Kind: kind, TaskID: taskID, Reason: "test"}, e.clock)
		if err != nil {
			t.Fatal(err)
		}
		others = append(others, id)
	}
	pass, _ := e.gateCmd(t, 0)
	gateID := e.queue(t, e.input(t, pass), 0, 0)

	cancel, errc, end := e.startExecutor(t, store.NewClaimer("test"), 1)
	e.waitState(t, gateID, store.CommandDone, end)
	cancel()
	if err := testenv.Receive(t, "the executor's Run to return", errc); err != nil {
		t.Fatalf("Run = %v; want nil after cancel", err)
	}
	for _, id := range others {
		if s := e.state(t, id); s != store.CommandQueued {
			t.Fatalf("command %d is %s after the executor ran; want queued", id, s)
		}
	}
}

func TestExecutorStopsClaimingOnCancelAndWaitsForRunningCommands(t *testing.T) {
	t.Parallel()
	e := setup(t)
	dir := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "log")
	held := e.queue(t, e.input(t, barrierCmd(dir, logFile, "held", "never")), 0, 0)

	cancel, errc, end := e.startExecutor(t, store.NewClaimer("test"), 2)
	testenv.EventuallyUntil(t, "the gate to start", func() bool { return len(readLines(t, logFile)) == 1 }, end)
	cancel()
	later, _ := e.gateCmd(t, 0)
	laterID := e.queue(t, e.input(t, later), 0, 0)
	if err := testenv.Receive(t, "the executor's Run to return", errc); err != nil {
		t.Fatalf("Run = %v; want nil after cancel", err)
	}
	// Run returned only once the running command had ended its run: interrupted, it is queued
	// again for the next executor, and holds no gate slot.
	if s := e.state(t, held); s != store.CommandQueued {
		t.Fatalf("interrupted command is %s after Run returned; want queued again", s)
	}
	if s := e.state(t, laterID); s != store.CommandQueued {
		t.Fatalf("command queued after cancel is %s; want queued", s)
	}
	if e.runs(t) != 0 {
		t.Fatalf("a gate command queued after cancel ran")
	}
	rel, ok, err := e.s.TryGateSlot(context.Background(), store.GateHolder{TaskID: "probe", PID: os.Getpid()}, 1)
	if err != nil || !ok {
		t.Fatalf("TryGateSlot after Run returned = %v, %v; want the slot free", ok, err)
	}
	if err := rel(); err != nil {
		t.Fatal(err)
	}
}

func TestExecutorReturnsErrorWhenClaimFails(t *testing.T) {
	t.Parallel()
	e := setup(t)
	pass, _ := e.gateCmd(t, 0)
	id := e.queue(t, e.input(t, pass), 0, 0)

	_, errc, _ := e.startExecutor(t, store.Claimer{}, 1)
	err := testenv.Receive(t, "the executor's Run to return", errc)
	if err == nil || !strings.Contains(err.Error(), "claim a gate command") || !strings.Contains(err.Error(), "no owner") {
		t.Fatalf("Run = %v; want an error naming the failed claim", err)
	}
	if s := e.state(t, id); s != store.CommandQueued {
		t.Fatalf("command is %s after the failed claim; want queued", s)
	}
	rel, ok, err := e.s.TryGateSlot(context.Background(), store.GateHolder{TaskID: "probe", PID: os.Getpid()}, 1)
	if err != nil || !ok {
		t.Fatalf("TryGateSlot after the failed claim = %v, %v; want the slot given back", ok, err)
	}
	if err := rel(); err != nil {
		t.Fatal(err)
	}
}
