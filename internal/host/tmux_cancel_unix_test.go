//go:build unix

package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// tcancelFake is a fake tmux whose call of one subcommand blocks on a FIFO barrier.
type tcancelFake struct {
	tm      *Tmux
	log     string // one line per tmux call
	blocked string // "<tmux pid> <child pid>" once the blocking call waits on the barrier
	fifo    string
	logDir  string // the worker's LogDir, where open writes the window file
}

// tcancelTmux writes a fake tmux that logs its argv and answers at once: has-session says the
// session is missing, new-session succeeds, new-window prints @7 without running the window's
// command (so the worker never writes its pid file) and kill-window succeeds. The call of
// subcommand block instead records its own pid and the pid of a child it starts, and waits
// with the child until the FIFO is written. Cleanup writes the FIFO, so a call the host failed
// to kill ends.
func tcancelTmux(t *testing.T, block string) *tcancelFake {
	t.Helper()
	dir := t.TempDir()
	f := &tcancelFake{log: filepath.Join(dir, "tmux.log"), blocked: filepath.Join(dir, "blocked"),
		fifo: filepath.Join(dir, "barrier"), logDir: filepath.Join(dir, "logs")}
	if err := syscall.Mkfifo(f.fifo, 0o600); err != nil {
		t.Fatalf("make the barrier FIFO: %v", err)
	}
	t.Cleanup(func() { tcancelRelease(t, f.fifo) })
	script := "#!/bin/sh\n" +
		"echo \"$*\" >> " + shQuote(f.log) + "\n" +
		"if [ \"$1\" = -L ]; then shift 2; fi\n" +
		"if [ \"$1\" = " + shQuote(block) + " ]; then\n" +
		"  cat " + shQuote(f.fifo) + " > /dev/null &\n" +
		"  echo \"$$ $!\" > " + shQuote(f.blocked+".tmp") + " && mv " + shQuote(f.blocked+".tmp") + " " + shQuote(f.blocked) + "\n" +
		"  wait\n" +
		"  exit 0\n" +
		"fi\n" +
		"case \"$1\" in\n" +
		"has-session) echo \"can't find session: ${3#=}\" >&2; exit 1 ;;\n" +
		"new-session) ;;\n" +
		"new-window) echo @7 ;;\n" +
		"kill-window) ;;\n" +
		"*) echo \"unexpected tmux call: $*\" >&2; exit 2 ;;\n" +
		"esac\n"
	bin := filepath.Join(dir, "tmux")
	testenv.WriteExecutable(t, bin, []byte(script))
	repo := filepath.Join(dir, "repo")
	for _, d := range []string{repo, f.logDir} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.tm = &Tmux{Bin: bin, RepoRoot: repo, Out: &wsTestBuffer{}, Getenv: fakeTmuxEnv(nil), Poll: 10 * time.Millisecond,
		StartTimeout: hangGuard, Grace: hangGuard, Pgrun: testenv.PgrunArgv(), CallTimeout: hangGuard}
	return f
}

// tcancelRelease writes the barrier FIFO without blocking, ending any call still waiting on it.
func tcancelRelease(t *testing.T, fifo string) {
	t.Helper()
	fd, err := syscall.Open(fifo, syscall.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Errorf("open the barrier FIFO to release the fake tmux: %v", err)
		return
	}
	if _, err := syscall.Write(fd, []byte("go\n")); err != nil {
		t.Errorf("write the barrier FIFO: %v", err)
	}
	if err := syscall.Close(fd); err != nil {
		t.Errorf("close the barrier FIFO: %v", err)
	}
}

// tcancelPIDs returns the pids the blocking call recorded, or nil while it has not.
func tcancelPIDs(path string) []int {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var pids []int
	for _, f := range strings.Fields(string(b)) {
		pid, err := strconv.Atoi(f)
		if err != nil {
			return nil
		}
		pids = append(pids, pid)
	}
	return pids
}

// tcancelGone waits until process pid no longer runs: it is gone or a zombie. A process that
// exits while its state is read is gone too.
func tcancelGone(t *testing.T, pid int) {
	t.Helper()
	testenv.Eventually(t, fmt.Sprintf("fake tmux process %d to be gone", pid), func() bool {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return true
		}
		state, _, err := procState(pid)
		switch {
		case errors.Is(err, errProcGone), errors.Is(err, syscall.ESRCH):
			return true
		case err != nil:
			t.Fatalf("process %d still exists and its state cannot be read: %v", pid, err)
		}
		return strings.HasPrefix(state, "Z")
	})
}

// tcancelWindowFile reports whether open recorded the window in a tmux-*.window file.
func tcancelWindowFile(t *testing.T, dir string) bool {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "tmux-*.window"))
	if err != nil {
		t.Fatal(err)
	}
	return len(m) > 0
}

// tcancelStart starts a worker on f's tmux host under ctx and returns a channel with Start's
// error and a channel closed once Start returned.
func tcancelStart(t *testing.T, ctx context.Context, f *tcancelFake) (<-chan error, <-chan struct{}) {
	t.Helper()
	tmp := t.TempDir()
	errs := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		hd, err := f.tm.Start(ctx, ProcSpec{Name: "w", Argv: []string{"/bin/sleep", sleepUntilKilled}, Env: []string{"PATH=/usr/bin:/bin"},
			Dir: tmp, StdoutPath: filepath.Join(tmp, "out"), LogDir: f.logDir})
		if err == nil {
			hd.Kill()
			hd.Wait()
		}
		errs <- err
	}()
	return errs, done
}

// tcancelCalls returns the logged tmux calls containing sub.
func tcancelCalls(t *testing.T, log, sub string) []string {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	var calls []string
	for _, line := range strings.Split(string(b), "\n") {
		if strings.Contains(line, sub) {
			calls = append(calls, line)
		}
	}
	return calls
}

func TestTmuxCancelStopsBlockedCall(t *testing.T) {
	t.Parallel()
	cases := []struct {
		block string
		never string // a tmux call that must not happen after the block
	}{
		{block: "has-session", never: "new-session"},
		{block: "new-session", never: "new-window"},
		{block: "new-window", never: "kill-window"},
	}
	for _, tc := range cases {
		t.Run(tc.block, func(t *testing.T) {
			t.Parallel()
			f := tcancelTmux(t, tc.block)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			errs, done := tcancelStart(t, ctx, f)
			end := testenv.End{What: "Start returned", C: done}
			testenv.EventuallyUntil(t, "tmux "+tc.block+" to block on the barrier", func() bool { return len(tcancelPIDs(f.blocked)) == 2 }, end)

			cancel()
			err := testenv.Receive(t, "the error of the cancelled Start", errs)
			if err == nil {
				t.Fatal("cancelled Start returned a handle, want an error")
			}
			if !errors.Is(err, context.Canceled) {
				t.Errorf("Start error = %v, want it to wrap context.Canceled", err)
			}
			if errors.Is(err, ErrHost) {
				t.Errorf("Start error = %v is a host failure, want a cancellation", err)
			}
			if want := "tmux " + tc.block + " stopped"; !strings.Contains(err.Error(), want) {
				t.Errorf("Start error = %q, want it to contain %q", err, want)
			}
			for _, pid := range tcancelPIDs(f.blocked) {
				tcancelGone(t, pid)
			}
			if calls := tcancelCalls(t, f.log, tc.never); len(calls) > 0 {
				t.Errorf("tmux %s ran after the cancelled %s:\n%s", tc.never, tc.block, read(t, f.log))
			}
		})
	}
}

func TestTmuxCancelAfterNewWindowKillsTheWindow(t *testing.T) {
	t.Parallel()
	f := tcancelTmux(t, "none")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errs, done := tcancelStart(t, ctx, f)
	end := testenv.End{What: "Start returned", C: done}
	// The window file is written once new-window returned: the window exists and Start waits
	// for a pid file its never-run command does not write.
	testenv.EventuallyUntil(t, "the window file of window @7", func() bool { return tcancelWindowFile(t, f.logDir) }, end)

	cancel()
	err := testenv.Receive(t, "the error of the cancelled Start", errs)
	if err == nil {
		t.Fatal("cancelled Start returned a handle, want an error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Start error = %v, want it to wrap context.Canceled", err)
	}
	if calls := tcancelCalls(t, f.log, "kill-window -t @7"); len(calls) != 1 {
		t.Errorf("kill-window -t @7 calls = %q, want one:\n%s", calls, read(t, f.log))
	}
	if tcancelWindowFile(t, f.logDir) {
		t.Errorf("the window file is still in %s after the window was killed", f.logDir)
	}
}

func TestTmuxCallTimeoutFailsWithHostError(t *testing.T) {
	t.Parallel()
	for _, block := range []string{"has-session", "new-window"} {
		t.Run(block, func(t *testing.T) {
			t.Parallel()
			f := tcancelTmux(t, block)
			f.tm.CallTimeout = time.Millisecond
			if block == "new-window" {
				f.tm.Session = "work" // no session lookup, which would time out first
			}
			errs, _ := tcancelStart(t, context.Background(), f)
			err := testenv.Receive(t, "the error of Start against a tmux that does not answer", errs)
			if err == nil {
				t.Fatal("Start against a blocked tmux returned a handle, want an error")
			}
			if !errors.Is(err, ErrHost) {
				t.Errorf("Start error = %v, want a host failure (ErrHost)", err)
			}
			if want := "tmux " + block + " did not answer within 1ms"; !strings.Contains(err.Error(), want) {
				t.Errorf("Start error = %q, want it to contain %q", err, want)
			}
			for _, pid := range tcancelPIDs(f.blocked) {
				tcancelGone(t, pid)
			}
		})
	}
}
