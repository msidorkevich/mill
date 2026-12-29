//go:build unix

package host

import (
	"context"
	"errors"
	"fmt"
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

// reapingTerminal runs the wrapper as the pane process of its window, as tmux does: it is the
// process's parent and reaps it. The process keeps running, with the wrapper's pid, after the
// wrapper has written the exit file, until the barrier file exists. Like tmux, whose SIGCHLD
// libutempter discards while kill-window removes the pane's utmp record, the terminal never
// reaps a pane process whose window was closed before it reaped it: that process stays a
// zombie. close records whether the wrapper had been reaped.
type reapingTerminal struct {
	barrier string
	reap    chan struct{} // closed by the test once the pane process is a zombie

	mu       sync.Mutex
	cmd      *exec.Cmd
	pid      int // the wrapper pid close checks; 0 = not set yet
	closed   bool
	reapedAt bool // the wrapper had been reaped when the window was closed
	dropped  bool // the window was closed first, so the terminal never reaped it
}

func (*reapingTerminal) kind() string { return "reaping" }

func (t *reapingTerminal) open(_ context.Context, label, dir string, argv []string, record string) (window, error) {
	// Sourcing the wrapper keeps its pid ($$) and its path on the command line; what follows
	// runs once it has written the exit file.
	script := `. "$0"; while [ ! -f "$1" ]; do sleep 1; done`
	cmd := exec.Command("sh", "-c", script, argv[len(argv)-1], t.barrier)
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.cmd = cmd
	t.mu.Unlock()
	go func() {
		<-t.reap
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.closed {
			t.dropped = true
			return
		}
		cmd.Wait()
	}()
	return reapingWindow{t}, nil
}

type reapingWindow struct{ t *reapingTerminal }

func (w reapingWindow) close() error {
	w.t.mu.Lock()
	defer w.t.mu.Unlock()
	w.t.closed = true
	w.t.reapedAt = errors.Is(syscall.Kill(w.t.pid, 0), syscall.ESRCH)
	return nil
}

func (w reapingWindow) exists() (bool, error) { return true, nil }

func (reapingWindow) String() string { return "reaping window w1" }

func TestKillClosesWindowOnlyAfterWrapperIsReaped(t *testing.T) {
	t.Parallel()
	logs := t.TempDir()
	barrier := filepath.Join(t.TempDir(), "barrier")
	term := &reapingTerminal{barrier: barrier, reap: make(chan struct{})}
	reapOnce := sync.OnceFunc(func() { close(term.reap) })
	t.Cleanup(func() {
		// A pane process the terminal dropped is reaped here, so the test leaves no zombie.
		reapOnce()
		term.mu.Lock()
		defer term.mu.Unlock()
		if term.dropped {
			term.cmd.Wait()
		}
	})
	cfg := wrapperConfig{poll: 10 * time.Millisecond, startTimeout: testenv.HangLimit(t), grace: 300 * time.Millisecond, pgrun: testenv.PgrunArgv()}
	hd, err := startWrapped(context.Background(), term, cfg, ProcSpec{
		Argv: []string{"/bin/sleep", sleepUntilKilled}, Env: []string{"PATH=/usr/bin:/bin"}, Dir: t.TempDir(), LogDir: logs,
	})
	if err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	term.pid = hd.wrapperPID
	term.mu.Unlock()

	killed := make(chan error, 1)
	go func() { killed <- hd.Kill() }()
	testenv.Eventually(t, "the wrapper to write its exit file", func() bool {
		_, err := os.Stat(hd.files.exit)
		return err == nil
	})
	if err := os.WriteFile(barrier, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	testenv.Eventually(t, fmt.Sprintf("wrapper %d to be a zombie", hd.wrapperPID), func() bool { return isZombie(hd.wrapperPID) })
	reapOnce()
	if err := testenv.Receive(t, "Kill to return", killed); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	term.mu.Lock()
	closed, reaped := term.closed, term.reapedAt
	term.mu.Unlock()
	if !closed || !reaped {
		t.Fatalf("window closed=%v with wrapper %d reaped=%v, want it closed only after the wrapper was reaped", closed, hd.wrapperPID, reaped)
	}
	if ex, err := hd.Wait(); err != nil || !ex.Signaled {
		t.Fatalf("Wait = %+v, %v, want signaled", ex, err)
	}
	waitGone(t, hd.wrapperPID)
}

func TestWaitReturnsExitCodeWhenTerminalNeverReapsWrapper(t *testing.T) {
	t.Parallel()
	logs := t.TempDir()
	barrier := filepath.Join(t.TempDir(), "barrier")
	// The terminal never reaps the wrapper while the test runs, as tmux does when another
	// window's kill-window dropped its SIGCHLD.
	term := &reapingTerminal{barrier: barrier, reap: make(chan struct{})}
	t.Cleanup(func() {
		close(term.reap)
		term.mu.Lock()
		defer term.mu.Unlock()
		if term.dropped {
			term.cmd.Wait()
		}
	})
	// A Wait that waited for the reap would hang until the test binary's deadline.
	cfg := wrapperConfig{poll: 10 * time.Millisecond, startTimeout: testenv.HangLimit(t), grace: 300 * time.Millisecond, pgrun: testenv.PgrunArgv()}
	hd, err := startWrapped(context.Background(), term, cfg, ProcSpec{
		Argv: []string{"/bin/sh", "-c", "exit 3"}, Env: []string{"PATH=/usr/bin:/bin"}, Dir: t.TempDir(), LogDir: logs,
	})
	if err != nil {
		t.Fatal(err)
	}
	testenv.Eventually(t, "the wrapper to write its exit file", func() bool {
		_, err := os.Stat(hd.files.exit)
		return err == nil
	})
	if err := os.WriteFile(barrier, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	testenv.Eventually(t, fmt.Sprintf("wrapper %d to be a zombie", hd.wrapperPID), func() bool { return isZombie(hd.wrapperPID) })

	type result struct {
		ex  Exit
		err error
	}
	waited := make(chan result, 1)
	go func() {
		ex, err := hd.Wait()
		waited <- result{ex, err}
	}()
	r := testenv.Receive(t, "Wait to return", waited)
	if r.err != nil || r.ex.Code != 3 || r.ex.Signaled {
		t.Fatalf("Wait = %+v, %v, want exit code 3, not signaled, no error", r.ex, r.err)
	}
	if !isZombie(hd.wrapperPID) {
		t.Fatalf("wrapper %d is no longer a zombie, want it still unreaped when Wait returned", hd.wrapperPID)
	}
	term.mu.Lock()
	closed := term.closed
	term.mu.Unlock()
	if !closed {
		t.Fatal("Wait left the window open, want it closed")
	}
}

// isZombie reports whether pid is a zombie: exited, but not reaped by its parent.
func isZombie(pid int) bool {
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

// startZombie starts a process in a group of its own that exits at once, and waits until it
// is a zombie: exited, but not reaped by this test. It is reaped when the test ends.
func startZombie(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Wait() })
	pid := cmd.Process.Pid
	testenv.Eventually(t, fmt.Sprintf("process %d to be a zombie", pid), func() bool { return isZombie(pid) })
	return pid
}

func TestProcessInfoReportsZombieAsNotAlive(t *testing.T) {
	t.Parallel()
	pid := startZombie(t)
	if _, _, alive, err := ProcessInfo(pid); err != nil || alive {
		t.Fatalf("ProcessInfo(zombie %d): alive=%v err=%v, want not alive and no error", pid, alive, err)
	}
}

func TestGroupMembersLeavesOutZombies(t *testing.T) {
	t.Parallel()
	pid := startZombie(t)
	if m, err := GroupMembers(pid); err != nil || len(m) != 0 {
		t.Fatalf("GroupMembers(group of zombie %d) = %v, %v, want no members", pid, m, err)
	}
}
