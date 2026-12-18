package gitx

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// hangCommand returns a remote.<name>.uploadpack/receivepack value that records its own pid
// and that of a child it starts, then never answers, and the two pid files. It is an inline
// sh command, not a script file: the first exec of a freshly written executable can take
// seconds on a loaded macOS machine.
func hangCommand(t *testing.T) (command string, pidFiles []string) {
	t.Helper()
	dir := t.TempDir()
	self, child := filepath.Join(dir, "self.pid"), filepath.Join(dir, "child.pid")
	command = `sh -c 'echo $$ > "$0"; read line < "$2" & echo $! > "$1"; wait' '` + self + `' '` + child + `' '` + blockingFifo(t) + `'`
	return command, []string{self, child}
}

// triggeredDeadline is a context whose deadline passes when trigger is cancelled, which must
// also cancel the embedded context.
type triggeredDeadline struct {
	context.Context
	trigger context.Context
}

func (c triggeredDeadline) Err() error {
	err := c.Context.Err()
	if err != nil && c.trigger.Err() != nil {
		return context.DeadlineExceeded
	}
	return err
}

// controlNetworkDeadline makes the deadline of network commands pass when expire is called, and
// not before, until restore is called. Callers must not be parallel.
func controlNetworkDeadline() (expire, restore func()) {
	trigger, expire := context.WithCancel(context.Background())
	old := networkContext
	networkContext = func(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(parent)
		context.AfterFunc(trigger, cancel)
		return triggeredDeadline{ctx, trigger}, cancel
	}
	return expire, func() { networkContext = old }
}

// expectTimeout configures key (remote.origin.uploadpack or receivepack) in r to hang, runs
// call, lets its network deadline pass once the hanging helper runs, and requires a timeout
// error for verb with no helper process left.
func expectTimeout(t *testing.T, r, key, verb string, call func() error) {
	t.Helper()
	command, pidFiles := hangCommand(t)
	mustRun(t, context.Background(), r, "config", key, command)
	expire, restore := controlNetworkDeadline()
	defer restore()
	done := make(chan error, 1)
	go func() { done <- call() }()
	pids := make([]int, len(pidFiles))
	testenv.Eventually(t, "the hanging helper of git "+verb+" to start", func() bool {
		select {
		case err := <-done:
			t.Fatalf("git %s with a hanging remote returned before its deadline: %v", verb, err)
		default:
		}
		for i, f := range pidFiles {
			pid, ok := readPid(f)
			if !ok {
				return false
			}
			pids[i] = pid
		}
		return true
	})
	expire()
	err := testenv.Receive(t, "git "+verb+" to return after its deadline", done)
	requireTimeoutError(t, err, verb, 5*time.Minute)
	for _, pid := range pids {
		testenv.Eventually(t, fmt.Sprintf("process %d of the hanging helper to be gone", pid), func() bool {
			return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
		})
	}
	mustRun(t, context.Background(), r, "config", "--unset", key)
}

func requireTimeoutError(t *testing.T, err error, verb string, d time.Duration) {
	t.Helper()
	if err == nil {
		t.Fatalf("git %s with a hanging remote succeeded", verb)
	}
	msg := err.Error()
	for _, want := range []string{"git " + verb, `"origin"`, "timed out after " + d.String(), "check the network and run again"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %v does not wrap context.DeadlineExceeded", err)
	}
}

func TestFetchTimesOutOnHangingRemote(t *testing.T) {
	ctx := testenv.HangContext(t)
	r := repo(t)
	bareRemote(t, r)
	fetch := func() error { return Fetch(ctx, r, "origin") }

	expectTimeout(t, r, "remote.origin.uploadpack", "fetch", fetch)
	// The lock is free again: a second fetch starts its helper (and times out the same way)
	// instead of waiting for the lock.
	expectTimeout(t, r, "remote.origin.uploadpack", "fetch", fetch)
	// And with a working remote configuration it succeeds.
	if err := fetch(); err != nil {
		t.Fatalf("Fetch after the timeout: %v", err)
	}
}

// The deadline is a real one here. It may pass before the hanging helper, or even git, has
// started; the error is the same.
func TestFetchTimesOutWhenNetworkTimeoutPasses(t *testing.T) {
	r := repo(t)
	bareRemote(t, r)
	command, _ := hangCommand(t)
	mustRun(t, context.Background(), r, "config", "remote.origin.uploadpack", command)
	old := networkTimeout
	networkTimeout = time.Millisecond
	defer func() { networkTimeout = old }()

	err := Fetch(testenv.HangContext(t), r, "origin")
	requireTimeoutError(t, err, "fetch", time.Millisecond)
}

func TestPushReviewTimesOutOnHangingRemote(t *testing.T) {
	ctx := testenv.HangContext(t)
	r := repo(t)
	bareRemote(t, r)
	sha := commitFile(t, r, "x.txt", "x\n", "x")

	expectTimeout(t, r, "remote.origin.receivepack", "push", func() error {
		return PushReview(ctx, r, "origin", sha, "review/x", "")
	})
	// The lock is free: a fetch does not wait for it.
	if err := Fetch(ctx, r, "origin"); err != nil {
		t.Fatalf("Fetch after the push timeout: %v", err)
	}
	// With a working remote the push goes through.
	if err := PushReview(ctx, r, "origin", sha, "review/x", ""); err != nil {
		t.Fatalf("PushReview after the timeout: %v", err)
	}
	got, ok, err := RemoteBranchSHA(ctx, r, "origin", "review/x")
	if err != nil || !ok || got != sha {
		t.Errorf("RemoteBranchSHA = %q, %v, %v; want %s", got, ok, err, sha)
	}
}

func TestLsRemoteTimesOutOnHangingRemote(t *testing.T) {
	ctx := testenv.HangContext(t)
	r := repo(t)
	bareRemote(t, r)

	expectTimeout(t, r, "remote.origin.uploadpack", "ls-remote", func() error {
		_, _, err := RemoteBranchSHA(ctx, r, "origin", "main")
		return err
	})
}
