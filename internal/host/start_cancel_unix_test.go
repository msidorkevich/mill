//go:build unix

package host

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// scancelTerminal runs the wrapper as the leader of its own process group, as a terminal runs
// a pane process; closing the window kills that group, as a terminal closing a pane does.
type scancelTerminal struct {
	exited chan struct{} // closed once the wrapper process has exited and been reaped

	mu     sync.Mutex
	pid    int
	closed bool
}

func (*scancelTerminal) kind() string { return "scancel" }

func (t *scancelTerminal) open(_ context.Context, label, dir string, argv []string, record string) (window, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.pid = cmd.Process.Pid
	t.mu.Unlock()
	go func() {
		cmd.Wait()
		close(t.exited)
	}()
	return scancelWindow{t}, nil
}

type scancelWindow struct{ t *scancelTerminal }

func (w scancelWindow) close() error {
	w.t.mu.Lock()
	defer w.t.mu.Unlock()
	w.t.closed = true
	if err := syscall.Kill(-w.t.pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

func (scancelWindow) exists() (bool, error) { return true, nil }

func (scancelWindow) String() string { return "scancel window w1" }

// scancelPID reads the pid a blocked pgrun prefix wrote, or 0 while it has not written it.
func scancelPID(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0
	}
	return pid
}

func TestStartCancelledAfterOpenClosesWindow(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	barrier := filepath.Join(tmp, "barrier")
	blockedPID := filepath.Join(tmp, "blocked.pid")
	t.Cleanup(func() {
		// Releases a wrapper the start failed to stop, so the test leaves nothing running.
		if err := os.WriteFile(barrier, nil, 0o644); err != nil {
			t.Errorf("write barrier: %v", err)
		}
	})
	// The pgrun prefix records its pid and blocks on the barrier, so the wrapper never writes
	// its pid file and Start keeps waiting for it.
	pgrun := append([]string{"sh", "-c", `echo "$$" > "$0.tmp" && mv "$0.tmp" "$0"; while [ ! -f "$1" ]; do sleep 1; done; shift; exec "$@"`, blockedPID, barrier}, testenv.PgrunArgv()...)
	cfg := wrapperConfig{poll: 10 * time.Millisecond, startTimeout: hangGuard, grace: hangGuard, pgrun: pgrun}
	term := &scancelTerminal{exited: make(chan struct{})}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		h   *wrapperHandle
		err error
	}
	results := make(chan result, 1)
	started := make(chan struct{})
	go func() {
		defer close(started)
		h, err := startWrapped(ctx, term, cfg, ProcSpec{
			Argv: []string{"/bin/sleep", sleepUntilKilled}, Env: []string{"PATH=/usr/bin:/bin"},
			Dir: t.TempDir(), StdoutPath: filepath.Join(tmp, "out"),
		})
		results <- result{h, err}
	}()
	end := testenv.End{What: "Start returned", C: started}
	testenv.EventuallyUntil(t, "the wrapper blocked before writing its pid file", func() bool { return scancelPID(blockedPID) > 0 }, end)

	cancel()
	res := testenv.Receive(t, "the result of the cancelled Start", results)
	if res.err == nil {
		res.h.Kill()
		t.Fatal("Start of a cancelled worker returned a handle, want an error")
	}
	if !errors.Is(res.err, ErrHost) || !strings.Contains(res.err.Error(), "cancelled") || !strings.Contains(res.err.Error(), "scancel window w1") {
		t.Fatalf("Start err = %v, want a host failure naming the cancellation and the window", res.err)
	}
	term.mu.Lock()
	closed := term.closed
	term.mu.Unlock()
	if !closed {
		t.Fatal("the window opened for the cancelled start was not closed")
	}
	testenv.Receive(t, "the wrapper to exit", term.exited)
	pid := scancelPID(blockedPID)
	testenv.Eventually(t, "the blocked wrapper child to be gone", func() bool {
		_, _, alive, err := ProcessInfo(pid)
		if err != nil {
			t.Fatalf("check pid %d: %v", pid, err)
		}
		return !alive
	})
}
