package gatecmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

const exsReason = "no longer wanted"

// exsLog is a log that several goroutines write.
type exsLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *exsLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *exsLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// exsBlockingGate is a gate command that writes its pid to a file and then blocks until it is
// killed: it reads a FIFO that nobody writes to, with shell builtins only, so it cannot end by
// itself however long the test takes. A gate that is gone was stopped.
func exsBlockingGate(t *testing.T) (cmd, pidFile string) {
	t.Helper()
	dir := t.TempDir()
	pidFile = filepath.Join(dir, "gate.pid")
	fifo := filepath.Join(dir, "never")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", fifo, err)
	}
	return "echo $$ > " + testenv.Quote(pidFile+".tmp") + " && mv " + testenv.Quote(pidFile+".tmp") + " " + testenv.Quote(pidFile) +
		" && exec 9<> " + testenv.Quote(fifo) + " && read -r _ <&9", pidFile
}

// exsWaitPID waits for the gate's pid file and returns the pid.
func exsWaitPID(t *testing.T, pidFile string, end testenv.End) int {
	t.Helper()
	var raw []byte
	testenv.EventuallyUntil(t, "the gate to start", func() bool {
		b, err := os.ReadFile(pidFile)
		raw = b
		return err == nil
	}, end)
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("pid file %s: %v", pidFile, err)
	}
	return pid
}

// exsGone reports whether process pid no longer exists.
func exsGone(pid int) bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

// exsStop stops command id as another process would: through a store of its own.
func exsStop(t *testing.T, e *env, id int64) {
	t.Helper()
	s, err := store.Open(context.Background(), e.d.Paths.DB, store.Options{Now: func() time.Time { return e.clock }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if ok, err := s.StopCommand(context.Background(), id, exsReason, e.clock); err != nil || !ok {
		t.Fatalf("StopCommand = %v, %v; want the running command stopped", ok, err)
	}
}

// exsAssertStopped checks that command id is skipped with the reason of exsStop and that the
// log says it was stopped, not queued again.
func exsAssertStopped(t *testing.T, e *env, id int64, log *exsLog) {
	t.Helper()
	c, err := e.s.CommandByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if c.State != store.CommandSkipped || c.Outcome != exsReason {
		t.Fatalf("stopped command is %s (%q); want skipped (%q)\n%s", c.State, c.Outcome, exsReason, log)
	}
	if want := fmt.Sprintf("gate %d: stopped: %s\n", id, exsReason); strings.Count(log.String(), want) != 1 {
		t.Fatalf("log does not hold %q once:\n%s", want, log)
	}
	if strings.Contains(log.String(), "queued again") {
		t.Fatalf("log reports the stopped command as queued again:\n%s", log)
	}
}

func TestExecutorStopsProcessOfStoppedCommandAndRunsTheNext(t *testing.T) {
	t.Parallel()
	e := setup(t)
	log := &exsLog{}
	e.d.Log = log
	gate, pidFile := exsBlockingGate(t)
	id := e.queue(t, e.input(t, gate), 0, 0)

	cancel, errc, end := e.startExecutor(t, store.NewClaimer("test"), 1)
	pid := exsWaitPID(t, pidFile, end)
	pass, _ := e.gateCmd(t, 0)
	next := e.queue(t, e.input(t, pass), 0, 0)
	exsStop(t, e, id)

	testenv.EventuallyUntil(t, "the process of the stopped gate to end", func() bool { return exsGone(pid) }, end)
	// The only slot was released: the next command runs.
	e.waitState(t, next, store.CommandDone, end)
	cancel()
	if err := testenv.Receive(t, "the executor's Run to return", errc); err != nil {
		t.Fatalf("Run = %v; want nil after a stopped command\n%s", err, log)
	}
	exsAssertStopped(t, e, id, log)
}

func TestExecutorDoesNotRequeueStoppedCommandWhenItsContextEnds(t *testing.T) {
	t.Parallel()
	e := setup(t)
	log := &exsLog{}
	e.d.Log = log
	gate, pidFile := exsBlockingGate(t)
	id := e.queue(t, e.input(t, gate), 0, 0)

	// The poll never comes, so it is the end of the context that interrupts the gate.
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	errc := make(chan error, 1)
	done := make(chan struct{})
	x := &Executor{Deps: e.d, Claimer: store.NewClaimer("test"), Poll: 1000 * time.Hour, MaxGates: func() int { return 1 }}
	go func() {
		defer close(done)
		errc <- x.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	pid := exsWaitPID(t, pidFile, testenv.End{What: "the executor's Run returned", C: done})
	exsStop(t, e, id)
	cancel()
	if err := testenv.Receive(t, "the executor's Run to return", errc); err != nil {
		t.Fatalf("Run = %v; want nil after cancel\n%s", err, log)
	}
	if !exsGone(pid) {
		t.Fatalf("gate process %d still runs after Run returned", pid)
	}
	exsAssertStopped(t, e, id, log)
}

func TestExecutorRequeuesInterruptedCommandThatWasNotStopped(t *testing.T) {
	t.Parallel()
	e := setup(t)
	log := &exsLog{}
	e.d.Log = log
	gate, pidFile := exsBlockingGate(t)
	id := e.queue(t, e.input(t, gate), 0, 0)

	cancel, errc, end := e.startExecutor(t, store.NewClaimer("test"), 1)
	exsWaitPID(t, pidFile, end)
	cancel()
	if err := testenv.Receive(t, "the executor's Run to return", errc); err != nil {
		t.Fatalf("Run = %v; want nil after cancel\n%s", err, log)
	}
	if s := e.state(t, id); s != store.CommandQueued {
		t.Fatalf("interrupted command is %s; want queued again\n%s", s, log)
	}
	if want := fmt.Sprintf("gate %d: interrupted; queued again\n", id); !strings.Contains(log.String(), want) {
		t.Fatalf("log lacks %q:\n%s", want, log)
	}
}

func TestExecutorFailsGateThatCannotRun(t *testing.T) {
	t.Parallel()
	e := setup(t)
	pass, _ := e.gateCmd(t, 0)
	id := e.queue(t, e.input(t, pass), 0, 0)
	// Without the task's branch the gate cannot tell the task's head.
	git(t, e.root, "worktree", "remove", "--force", e.wt)
	git(t, e.root, "branch", "-D", "mill/"+taskID)

	cancel, errc, end := e.startExecutor(t, store.NewClaimer("test"), 1)
	e.waitState(t, id, store.CommandFailed, end)
	cancel()
	if err := testenv.Receive(t, "the executor's Run to return", errc); err != nil {
		t.Fatalf("Run = %v; want nil after a gate that could not run", err)
	}
	c, err := e.s.CommandByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c.Outcome, "the gate could not run: ") {
		t.Fatalf("outcome = %q; want it to say that the gate could not run", c.Outcome)
	}
}
