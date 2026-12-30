//go:build unix

package runner

import (
	"context"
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

const (
	frsModeEnv    = "FRS_HELPER_MODE"
	frsBarrierEnv = "FRS_BARRIER"
)

// TestFrsHelperProcess is not a test: the tests below re-run the test binary on it. In mode
// "parent" it starts a "child" in a session of its own, records the child's pid in the barrier
// file and waits. In mode "child" it blocks until it is killed.
func TestFrsHelperProcess(t *testing.T) {
	switch os.Getenv(frsModeEnv) {
	case "":
		return
	case "child":
		// Sleep rather than select{}: without cgo the runtime would report a deadlock and
		// crash the child before it can be stopped.
		for {
			time.Sleep(time.Hour)
		}
	case "parent":
		cmd := exec.Command(os.Args[0], "-test.run=^TestFrsHelperProcess$")
		cmd.Env = append(os.Environ(), frsModeEnv+"=child")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			t.Fatalf("start child: %v", err)
		}
		barrier := os.Getenv(frsBarrierEnv)
		if err := os.WriteFile(barrier+".tmp", []byte(strconv.Itoa(cmd.Process.Pid)), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(barrier+".tmp", barrier); err != nil {
			t.Fatal(err)
		}
		_ = cmd.Wait()
	}
}

// frsGone reports whether pid no longer exists or is a zombie.
func frsGone(pid int) bool {
	if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
		return true
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		// ps exits non-zero when the process does not exist.
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

func TestFakeStoppedRunStopsChildren(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	barrier := filepath.Join(dir, "child.pid")
	f := NewFake(Script{RoleImplementer: {{
		Shell: `exec "$FRS_EXE" -test.run='^TestFrsHelperProcess$'`,
	}}})
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	type outcome struct {
		res Result
		err error
	}
	done := make(chan outcome, 1)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		res, err := f.Run(ctx, Request{
			Role: RoleImplementer,
			Dir:  dir,
			Env: []string{
				"PATH=" + os.Getenv("PATH"),
				"FRS_EXE=" + exe,
				frsModeEnv + "=parent",
				frsBarrierEnv + "=" + barrier,
			},
		})
		done <- outcome{res, err}
	}()
	end := testenv.End{What: "Fake.Run returned", C: ended}

	var pid int
	testenv.EventuallyUntil(t, "the child to record its pid", func() bool {
		b, err := os.ReadFile(barrier)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil && pid > 0
	}, end)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	if frsGone(pid) {
		t.Fatalf("child %d is not running before the cancel", pid)
	}

	cancel(context.DeadlineExceeded)
	got := testenv.ReceiveUntil(t, "Fake.Run's result", done, end)
	if got.err != nil || got.res.Status != StatusCancelled {
		t.Fatalf("Run = %+v, %v; want StatusCancelled", got.res, got.err)
	}
	testenv.Eventually(t, "the child in its own session to be gone", func() bool { return frsGone(pid) })
}
