//go:build unix

package host

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// ehsHelperEnv turns the test binary into a process of a worker's tree:
//   - "worker" starts a "hold" child in a session of its own, writes the child's pid to the
//     file named in ehsPidEnv and lives until it is killed;
//   - "hold" lives until it is killed.
const (
	ehsHelperEnv = "MILL_TEST_EHS_HELPER"
	ehsPidEnv    = "MILL_TEST_EHS_PID"
)

func init() {
	switch os.Getenv(ehsHelperEnv) {
	case "":
		return
	case "worker":
		ehsWorker()
	case "hold":
	default:
		ehsFail(fmt.Errorf("unknown mode %q", os.Getenv(ehsHelperEnv)))
	}
	for {
		time.Sleep(time.Hour)
	}
}

func ehsFail(err error) {
	os.Stderr.WriteString("ehs helper: " + err.Error() + "\n")
	os.Exit(127)
}

// ehsWorker starts the session-leader child and writes its pid to the barrier file.
func ehsWorker() {
	exe, err := os.Executable()
	if err != nil {
		ehsFail(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), ehsHelperEnv + "=hold"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		ehsFail(err)
	}
	file := os.Getenv(ehsPidEnv)
	if err := os.WriteFile(file+".tmp", []byte(strconv.Itoa(cmd.Process.Pid)), 0o644); err != nil {
		ehsFail(err)
	}
	if err := os.Rename(file+".tmp", file); err != nil {
		ehsFail(err)
	}
}

// ehsReadPID reads the pid in the barrier file, or 0 while it has not been written.
func ehsReadPID(path string) int {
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

func TestExecHostStopsSessionChild(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	h, err := NewExec().Start(ctx, ProcSpec{
		Argv: []string{exe},
		Env:  []string{"PATH=" + os.Getenv("PATH"), ehsHelperEnv + "=worker", ehsPidEnv + "=" + pidFile},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	type result struct {
		ex  Exit
		err error
	}
	results := make(chan result, 1)
	waited := make(chan struct{})
	go func() {
		defer close(waited)
		ex, err := h.Wait()
		results <- result{ex, err}
	}()

	var child int
	testenv.EventuallyUntil(t, "the worker to write its child's pid", func() bool {
		child = ehsReadPID(pidFile)
		return child > 0
	}, testenv.End{What: "the worker's Wait returned", C: waited})
	t.Cleanup(func() {
		// Stops a child the host failed to stop, so the test leaves nothing running.
		if _, _, alive, err := ProcessInfo(child); err == nil && alive {
			if err := syscall.Kill(child, syscall.SIGKILL); err != nil {
				t.Errorf("kill leftover child %d: %v", child, err)
			}
		}
	})

	cancel(context.DeadlineExceeded)
	res := testenv.Receive(t, "the Wait of the cancelled worker", results)
	if res.err != nil {
		t.Fatalf("Wait: %v", res.err)
	}
	if !res.ex.Signaled {
		t.Fatalf("exit = %+v, want signaled", res.ex)
	}
	testenv.Eventually(t, fmt.Sprintf("the worker's session-leader child %d to be gone", child), func() bool {
		_, _, alive, err := ProcessInfo(child)
		if err != nil {
			t.Fatalf("check pid %d: %v", child, err)
		}
		return !alive
	})
}
