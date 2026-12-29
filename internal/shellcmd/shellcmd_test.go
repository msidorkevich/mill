package shellcmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// signalWriter collects what is written to it and closes seen once it contains want.
type signalWriter struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	want string
	seen chan struct{}
	once sync.Once
}

func newSignalWriter(want string) *signalWriter {
	return &signalWriter{want: want, seen: make(chan struct{})}
}

func (w *signalWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	if strings.Contains(w.buf.String(), w.want) {
		w.once.Do(func() { close(w.seen) })
	}
	return len(p), nil
}

func (w *signalWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// backgroundScript starts `sleep 300` in the background, writes its pid to pidfile, prints
// started and waits for it.
func backgroundScript(pidfile string) string {
	return "sleep 300 & echo $! > " + pidfile + "; echo started; wait"
}

// readPid reads the pid the script wrote and kills that process when the test ends, so a
// failing test leaves nothing behind.
func readPid(t *testing.T, pidfile string) int {
	t.Helper()
	data, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse pid file %q: %v", data, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

func gone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// runAsync runs spec in a goroutine and returns the result channel and the End closed when
// Run returns.
func runAsync(ctx context.Context, spec Spec) (<-chan Result, testenv.End) {
	results := make(chan Result, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		results <- Run(ctx, spec)
	}()
	return results, testenv.End{What: "Run returned", C: done}
}

func TestRunTimeoutKillsBackgroundChild(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	out := newSignalWriter("started")
	fire := make(chan time.Time, 1)
	var asked time.Duration
	var askedMu sync.Mutex
	spec := Spec{
		Argv:    Shell(backgroundScript(pidfile)),
		Dir:     dir,
		Stdout:  out,
		Timeout: time.Hour,
		After: func(d time.Duration) <-chan time.Time {
			askedMu.Lock()
			asked = d
			askedMu.Unlock()
			return fire
		},
	}
	results, end := runAsync(t.Context(), spec)
	testenv.ReceiveUntil(t, "started on stdout", out.seen, end)
	pid := readPid(t, pidfile)
	fire <- time.Time{}
	res := testenv.Receive(t, "the result of Run", results)

	if !res.TimedOut || res.Canceled {
		t.Fatalf("TimedOut = %v, Canceled = %v, want timed out only", res.TimedOut, res.Canceled)
	}
	if res.ExitCode != -1 {
		t.Fatalf("ExitCode = %d, want -1", res.ExitCode)
	}
	if res.Err != nil {
		t.Fatalf("Err = %v, want nil", res.Err)
	}
	askedMu.Lock()
	if asked != time.Hour {
		t.Fatalf("After was asked for %s, want the Spec timeout %s", asked, time.Hour)
	}
	askedMu.Unlock()
	testenv.Eventually(t, "the background sleep to be killed", func() bool { return gone(pid) })
}

func TestRunTimeoutFromContextDeadline(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer cancel()
	res := Run(ctx, Spec{Argv: Shell("exit 0"), Dir: t.TempDir()})
	if !res.TimedOut || res.Canceled || res.ExitCode != -1 || res.Err != nil {
		t.Fatalf("Result = %+v, want timed out with exit -1 and no error", res)
	}
}

func TestRunCancelKillsBackgroundChild(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	out := newSignalWriter("started")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	spec := Spec{
		Argv:    Shell(backgroundScript(pidfile)),
		Dir:     dir,
		Stdout:  out,
		Timeout: time.Hour,
		After:   func(time.Duration) <-chan time.Time { return nil },
	}
	results, end := runAsync(ctx, spec)
	testenv.ReceiveUntil(t, "started on stdout", out.seen, end)
	pid := readPid(t, pidfile)
	cancel()
	res := testenv.Receive(t, "the result of Run", results)

	if !res.Canceled || res.TimedOut {
		t.Fatalf("Canceled = %v, TimedOut = %v, want cancelled only", res.Canceled, res.TimedOut)
	}
	if res.ExitCode != -1 {
		t.Fatalf("ExitCode = %d, want -1", res.ExitCode)
	}
	if res.Err != nil {
		t.Fatalf("Err = %v, want nil", res.Err)
	}
	testenv.Eventually(t, "the background sleep to be killed", func() bool { return gone(pid) })
}

func TestRunKillsLeftoverChildAfterExit(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	// The child's output goes elsewhere so it does not hold the pipes open.
	res := Run(t.Context(), Spec{
		Argv: Shell("sleep 300 >/dev/null 2>&1 & echo $! > " + pidfile + "; exit 0"),
		Dir:  dir,
	})
	pid := readPid(t, pidfile)
	if res.ExitCode != 0 || res.TimedOut || res.Canceled || res.Err != nil {
		t.Fatalf("Result = %+v, want exit 0 and no error", res)
	}
	testenv.Eventually(t, "the leftover background sleep to be killed", func() bool { return gone(pid) })
}

func TestRunReportsExitCodeAndStreams(t *testing.T) {
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	res := Run(t.Context(), Spec{
		Argv:   Shell(`read line; echo "out:$line:$FOO:$(pwd)"; echo err >&2; exit 3`),
		Dir:    dir,
		Env:    []string{"FOO=bar", "PATH=" + os.Getenv("PATH")},
		Stdin:  strings.NewReader("hello\n"),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if res.ExitCode != 3 || res.TimedOut || res.Canceled || res.Err != nil {
		t.Fatalf("Result = %+v, want exit 3 and no error", res)
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := stdout.String(), "out:hello:bar:"+realDir+"\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if got := stderr.String(); got != "err\n" {
		t.Fatalf("stderr = %q, want %q", got, "err\n")
	}
}

func TestRunReportsStartFailure(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	res := Run(t.Context(), Spec{Argv: Shell("exit 0"), Dir: missing})
	if res.Err == nil || res.ExitCode != -1 || res.TimedOut || res.Canceled {
		t.Fatalf("Result = %+v, want a start error with exit -1", res)
	}
	if !strings.Contains(res.Err.Error(), "start sh -c exit 0") {
		t.Fatalf("Err = %v, want it to name the command that failed to start", res.Err)
	}

	res = Run(t.Context(), Spec{Argv: []string{filepath.Join(missing, "prog")}})
	if res.Err == nil || res.ExitCode != -1 {
		t.Fatalf("Result = %+v, want a start error for a missing program", res)
	}

	res = Run(t.Context(), Spec{})
	if res.Err == nil || res.ExitCode != -1 {
		t.Fatalf("Result = %+v, want an error for an empty argv", res)
	}
}

func TestRunReportsKillFailure(t *testing.T) {
	killFailed := errors.New("kill failed")
	saved := defaultKillGroup
	t.Cleanup(func() { defaultKillGroup = saved })
	defaultKillGroup = func(pgid int) error {
		// Still kill the group so nothing is left behind, but report a failure.
		if err := saved(pgid); err != nil {
			t.Errorf("kill group %d: %v", pgid, err)
		}
		return killFailed
	}

	res := Run(t.Context(), Spec{Argv: Shell("exit 0"), Dir: t.TempDir()})
	if !errors.Is(res.Err, killFailed) {
		t.Fatalf("Err = %v, want it to wrap the kill failure", res.Err)
	}
	if res.ExitCode != -1 {
		t.Fatalf("ExitCode = %d, want -1 for a run whose leftovers could not be killed", res.ExitCode)
	}

	// A kill failure on cancel is reported too.
	dir := t.TempDir()
	out := newSignalWriter("started")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	results, end := runAsync(ctx, Spec{Argv: Shell("echo started; exec sleep 300"), Dir: dir, Stdout: out})
	testenv.ReceiveUntil(t, "started on stdout", out.seen, end)
	cancel()
	res = testenv.Receive(t, "the result of Run", results)
	if !res.Canceled || !errors.Is(res.Err, killFailed) {
		t.Fatalf("Result = %+v, want cancelled with the kill failure in Err", res)
	}
	if strings.Count(res.Err.Error(), "kill failed") != 2 {
		t.Fatalf("Err = %v, want both the cancel kill and the leftover kill failures", res.Err)
	}
}
