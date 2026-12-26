//go:build darwin || linux

package detach

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

func TestStartWaitedDeliversExitCodeAndReapsChild(t *testing.T) {
	t.Parallel()
	logPath := filepath.Join(t.TempDir(), "logs", "waited.log")
	pid, exited, err := StartWaited("/bin/sh", t.TempDir(),
		[]string{"-c", "echo boom; echo $" + store.OpOriginEnv + "; exit 3"}, logPath, store.OpOriginAuto)
	if err != nil {
		t.Fatal(err)
	}
	if pid <= 0 {
		t.Errorf("pid = %d, want the started process's id", pid)
	}

	exit := testenv.Receive(t, "the child's exit", exited)
	if exit.Err != nil {
		t.Fatalf("waiting failed: %v", exit.Err)
	}
	if exit.Code != 3 {
		t.Errorf("exit code = %d, want 3", exit.Code)
	}
	if testenv.Receive(t, "the channel's close", receivedMore(exited)) {
		t.Error("the channel delivered a second Exit, want it closed after one")
	}

	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if log := string(b); !strings.Contains(log, "boom\n") || !strings.Contains(log, store.OpOriginAuto+"\n") {
		t.Errorf("log = %q, want the child's output and its origin %q", log, store.OpOriginAuto)
	}

	var status syscall.WaitStatus
	if _, err := syscall.Wait4(pid, &status, syscall.WNOHANG, nil); !errors.Is(err, syscall.ECHILD) {
		t.Errorf("Wait4(%d, WNOHANG) error = %v, want ECHILD: the child was not reaped", pid, err)
	}
}

func TestStartWaitedReportsSignalAsMinusOne(t *testing.T) {
	t.Parallel()
	logPath := filepath.Join(t.TempDir(), "waited.log")
	_, exited, err := StartWaited("/bin/sh", t.TempDir(), []string{"-c", "kill -KILL $$"}, logPath, store.OpOriginAuto)
	if err != nil {
		t.Fatal(err)
	}
	exit := testenv.Receive(t, "the child's exit", exited)
	if exit.Err != nil || exit.Code != -1 {
		t.Errorf("exit = %+v, want code -1 and no error", exit)
	}
}

// receivedMore delivers whether the next receive from ch got a value rather than seeing ch
// closed, so testenv.Receive can wait for the close.
func receivedMore(ch <-chan Exit) <-chan bool {
	out := make(chan bool, 1)
	go func() {
		_, ok := <-ch
		out <- ok
	}()
	return out
}
