package reach

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/testenv"
)

// rcmdScript starts a background sleep, records its pid in pidfile and blocks reading fifo.
func rcmdScript(pidfile, fifo string) string {
	return "sleep 300 & echo $! > " + testenv.Quote(pidfile) + "; echo started; read x < " + testenv.Quote(fifo)
}

func rcmdGone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// rcmdStart runs ReachPaths with the script in a goroutine and returns the recorded background
// pid once it is known, the error channel and the end signal.
func rcmdStart(t *testing.T, ctx context.Context) (pid int, errs <-chan error, end testenv.End) {
	t.Helper()
	dir, _, head := changeRepo(t, "b.go")
	tmp := t.TempDir()
	pidfile := filepath.Join(tmp, "pid")
	fifo := filepath.Join(tmp, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := new(config.Config)
	*cfg = config.Default()
	cfg.CIReachCmd = rcmdScript(pidfile, fifo)

	ch := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := ReachPaths(ctx, cfg, dir, head, []string{"b.go"})
		ch <- err
	}()
	end = testenv.End{What: "ReachPaths", C: done}
	testenv.EventuallyUntil(t, "the script to record the background pid", func() bool {
		data, err := os.ReadFile(pidfile)
		if err != nil {
			return false
		}
		p, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			return false
		}
		pid = p
		return true
	}, end)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid, ch, end
}

func TestReachCmdCancelKillsBackgroundChild(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pid, errs, _ := rcmdStart(t, ctx)
	cancel()
	err := testenv.Receive(t, "the result of ReachPaths", errs)
	if err == nil || !strings.Contains(err.Error(), "was interrupted") {
		t.Fatalf("error = %v, want one that says the command was interrupted", err)
	}
	testenv.Eventually(t, "the background sleep to be killed", func() bool { return rcmdGone(pid) })
}

func TestReachCmdTimeoutKillsBackgroundChild(t *testing.T) {
	fire := make(chan time.Time, 1)
	oldAfter, oldTimeout := cmdAfter, cmdTimeout
	cmdAfter = func(time.Duration) <-chan time.Time { return fire }
	cmdTimeout = time.Hour
	t.Cleanup(func() { cmdAfter, cmdTimeout = oldAfter, oldTimeout })

	pid, errs, _ := rcmdStart(t, t.Context())
	fire <- time.Time{}
	err := testenv.Receive(t, "the result of ReachPaths", errs)
	if err == nil || !strings.Contains(err.Error(), "timed out after 1h0m0s") {
		t.Fatalf("error = %v, want one that says the command timed out after 1h0m0s", err)
	}
	testenv.Eventually(t, "the background sleep to be killed", func() bool { return rcmdGone(pid) })
}
