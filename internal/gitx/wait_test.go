package gitx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// withLockWait returns a copy of ctx and a channel that receives the path of a lock file when
// a call made with that context starts to wait for it.
func withLockWait(ctx context.Context) (context.Context, <-chan string) {
	waiting := make(chan string, 1)
	return context.WithValue(ctx, lockWaitKey{}, func(path string) {
		select {
		case waiting <- path:
		default: // an earlier wait is already reported
		}
	}), waiting
}

// requireLockWait runs lock while the lock file lockPath is held, and cancels its context once
// it waits for the lock. It fails the test unless lock waits, and then returns an error that
// reports the cancellation and names the lock file. lock returns nil if it got the lock.
func requireLockWait(t *testing.T, lockPath string, lock func(ctx context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	ctx, waiting := withLockWait(ctx)
	done := make(chan error, 1)
	go func() { done <- lock(ctx) }()
	select {
	case path := <-waiting:
		if path != lockPath {
			t.Errorf("waits for the lock %s, want %s", path, lockPath)
		}
	case err := <-done:
		t.Fatalf("returned %v without waiting for the held lock %s", err, lockPath)
	}
	cancel()
	err := testenv.Receive(t, "the cancelled wait for "+lockPath+" to end", done)
	if err == nil {
		t.Fatalf("got the lock %s while it was held", lockPath)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error %v does not report the cancelled context", err)
	}
	if !strings.Contains(err.Error(), lockPath) {
		t.Errorf("error %q does not name the lock file %s", err, lockPath)
	}
}

// blockingFifo returns a FIFO on which a reader blocks until the test ends. The test holds the
// write end, so a process that outlives the test reads the end of the file and exits.
func blockingFifo(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	// Opened for reading too, so that the open does not wait for a reader.
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return path
}

// readPid returns the pid that a shell wrote to path with echo; ok is false while the file is
// missing or incomplete.
func readPid(path string) (pid int, ok bool) {
	raw, err := os.ReadFile(path)
	if err != nil || !strings.HasSuffix(string(raw), "\n") {
		return 0, false
	}
	pid, err = strconv.Atoi(strings.TrimSpace(string(raw)))
	return pid, err == nil
}
