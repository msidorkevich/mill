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
	"time"
)

// hangCommand returns a remote.<name>.uploadpack/receivepack value that records its own pid
// and that of a child it starts, then never answers, and the two pid files. It is an inline
// sh command, not a script file: the first exec of a freshly written executable can take
// seconds on a loaded macOS machine, longer than the lowered deadline.
func hangCommand(t *testing.T) (command string, pidFiles []string) {
	t.Helper()
	dir := t.TempDir()
	self, child := filepath.Join(dir, "self.pid"), filepath.Join(dir, "child.pid")
	command = `sh -c 'echo $$ > "$0"; sleep 300 & echo $! > "$1"; wait' '` + self + `' '` + child + `'`
	return command, []string{self, child}
}

// helperStarted reports whether the hanging helper wrote both pid files.
func helperStarted(pidFiles []string) bool {
	for _, f := range pidFiles {
		if _, err := os.Stat(f); err != nil {
			return false
		}
	}
	return true
}

// expectTimeout configures key (remote.origin.uploadpack or receivepack) in r to hang, runs
// call under a lowered network deadline and requires a timeout error for verb with no
// helper process left. When git was killed before the helper even started (a loaded
// machine), it retries with a doubled deadline, up to 8s. It returns how long call took.
func expectTimeout(t *testing.T, r, key, verb string, call func() error) time.Duration {
	t.Helper()
	ctx := context.Background()
	for d := time.Second; ; d *= 2 {
		command, pids := hangCommand(t)
		mustRun(t, ctx, r, "config", key, command)
		lowerNetworkTimeout(t, d)
		start := time.Now()
		err := call()
		took := time.Since(start)
		if !helperStarted(pids) && d < 8*time.Second {
			continue
		}
		requireTimeoutError(t, err, verb, d)
		requireGone(t, pids)
		mustRun(t, ctx, r, "config", "--unset", key)
		return took
	}
}

// requireGone fails unless every process recorded in pidFiles is gone within a deadline.
func requireGone(t *testing.T, pidFiles []string) {
	t.Helper()
	for _, f := range pidFiles {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("the hanging helper never started (%s): %v", f, err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for syscall.Kill(pid, 0) == nil {
			if time.Now().After(deadline) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				t.Fatalf("process %d from %s is still running after the timeout", pid, f)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// lowerNetworkTimeout sets the network deadline for the test; callers must not be parallel.
func lowerNetworkTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := networkTimeout
	networkTimeout = d
	t.Cleanup(func() { networkTimeout = old })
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
	ctx := context.Background()
	r := repo(t)
	bareRemote(t, r)
	fetch := func() error { return Fetch(ctx, r, "origin") }

	if d := expectTimeout(t, r, "remote.origin.uploadpack", "fetch", fetch); d > networkTimeout+10*time.Second {
		t.Errorf("Fetch took %v to give up", d)
	}
	// The lock is free again: a second fetch runs (and times out the same way) instead of
	// waiting for the lock.
	if d := expectTimeout(t, r, "remote.origin.uploadpack", "fetch", fetch); d > networkTimeout+10*time.Second {
		t.Errorf("second Fetch took %v: the lock was not released", d)
	}
	// And with a working remote configuration it succeeds.
	if err := fetch(); err != nil {
		t.Fatalf("Fetch after the timeout: %v", err)
	}
}

func TestPushReviewTimesOutOnHangingRemote(t *testing.T) {
	ctx := context.Background()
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
	ctx := context.Background()
	r := repo(t)
	bareRemote(t, r)

	expectTimeout(t, r, "remote.origin.uploadpack", "ls-remote", func() error {
		_, _, err := RemoteBranchSHA(ctx, r, "origin", "main")
		return err
	})
}
