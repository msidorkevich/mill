package gitx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func recSleep(rec *[]time.Duration) func(context.Context, time.Duration) error {
	return func(ctx context.Context, d time.Duration) error {
		*rec = append(*rec, d)
		return ctx.Err()
	}
}

func TestFetchRetrySucceedsAfterOneFailure(t *testing.T) {
	calls := 0
	var slept []time.Duration
	fetch := func(ctx context.Context, dir, remote string) error {
		calls++
		if calls == 1 {
			return errors.New("boom")
		}
		return nil
	}
	if err := FetchRetry(context.Background(), fetch, recSleep(&slept), "d", "origin"); err != nil {
		t.Fatalf("err = %v", err)
	}
	if calls != 2 || len(slept) != 1 || slept[0] != fetchBackoff[0] {
		t.Fatalf("calls=%d slept=%v", calls, slept)
	}
}

func TestFetchRetryGivesUpAfterAllAttempts(t *testing.T) {
	last := errors.New("network down")
	calls := 0
	var slept []time.Duration
	fetch := func(ctx context.Context, dir, remote string) error { calls++; return last }
	err := FetchRetry(context.Background(), fetch, recSleep(&slept), "d", "origin")
	want := "fetch origin: could not reach remote origin after 3 attempts: network down; the next pass retries"
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if !errors.Is(err, last) {
		t.Fatalf("error does not wrap last error")
	}
	if calls != FetchAttempts || len(slept) != 2 {
		t.Fatalf("calls=%d slept=%v", calls, slept)
	}
}

func TestFetchRetryStopsWhenContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	var slept []time.Duration
	fetch := func(ctx context.Context, dir, remote string) error {
		calls++
		cancel()
		return errors.New("boom")
	}
	err := FetchRetry(ctx, fetch, recSleep(&slept), "d", "origin")
	if err == nil || calls != 1 || len(slept) != 0 {
		t.Fatalf("err=%v calls=%d slept=%v", err, calls, slept)
	}
	// Already cancelled: no fetch at all.
	calls = 0
	err = FetchRetry(ctx, fetch, recSleep(&slept), "d", "origin")
	if !errors.Is(err, context.Canceled) || calls != 0 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestFetchRetryStopsWhenSleepIsCancelled(t *testing.T) {
	calls := 0
	fetch := func(ctx context.Context, dir, remote string) error { calls++; return errors.New("boom") }
	sleep := func(ctx context.Context, d time.Duration) error { return context.Canceled }
	err := FetchRetry(context.Background(), fetch, sleep, "d", "origin")
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestFetchRetryDoesNotRetryInvalidRemote(t *testing.T) {
	calls := 0
	fetch := func(ctx context.Context, dir, remote string) error { calls++; return errors.New("x") }
	for _, r := range []string{"", "-bad"} {
		if err := FetchRetry(context.Background(), fetch, recSleep(new([]time.Duration)), "d", r); err == nil {
			t.Fatalf("remote %q: want error", r)
		}
	}
	if calls != 0 {
		t.Fatalf("calls = %d", calls)
	}
}

func TestFetchRetrySleepContextReturnsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := SleepContext(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

// fastLockWait sets lockWait to a millisecond for the test.
func fastLockWait(t *testing.T) {
	old := lockWait
	lockWait = time.Millisecond
	t.Cleanup(func() { lockWait = old })
}

// heldLock creates a lock file in a temporary directory and returns its path and the error git
// gives when it finds it.
func heldLock(t *testing.T) (string, error) {
	path := filepath.Join(t.TempDir(), "index.lock")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return path, errors.New("fatal: Unable to create '" + path + "': File exists.\n\nAnother git process seems to be running in this repository")
}

func TestFetchRetryWaitsForGitLockUntilReleased(t *testing.T) {
	fastLockWait(t)
	path, lockErr := heldLock(t)
	// More failed fetches than any fixed budget allowed before (20): the lock is released by the
	// fake fetch itself on its 25th failure, so only a wait that lasts until release succeeds.
	const held = 25
	calls := 0
	var slept []time.Duration
	fetch := func(ctx context.Context, dir, remote string) error {
		calls++
		if calls <= held {
			if calls == held {
				if err := os.Remove(path); err != nil {
					t.Errorf("release lock: %v", err)
				}
			}
			return lockErr
		}
		return nil
	}
	if err := FetchRetry(context.Background(), fetch, recSleep(&slept), "d", "origin"); err != nil {
		t.Fatalf("err = %v", err)
	}
	// No network attempt used up: no backoff sleep, and the fetch after release succeeds.
	if calls != held+1 || len(slept) != 0 {
		t.Fatalf("calls=%d slept=%v", calls, slept)
	}
}

func TestFetchRetryNamesStaleGitLock(t *testing.T) {
	fastLockWait(t)
	path, lockErr := heldLock(t)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	old := lockNow
	lockNow = func() time.Time { return st.ModTime().Add(staleLockAge + time.Minute) }
	t.Cleanup(func() { lockNow = old })
	calls := 0
	fetch := func(ctx context.Context, dir, remote string) error { calls++; return lockErr }
	err = FetchRetry(context.Background(), fetch, recSleep(new([]time.Duration)), "d", "origin")
	if err == nil || !errors.Is(err, lockErr) {
		t.Fatalf("err = %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1: a stale lock ends the fetch at once", calls)
	}
	if !strings.Contains(err.Error(), "stale") || !strings.Contains(err.Error(), "remove the stale lock file "+path) {
		t.Fatalf("err = %v, want it to name the stale lock %s and say to remove it", err, path)
	}
}

func TestFetchRetryWaitsForGitLockNotYetStale(t *testing.T) {
	fastLockWait(t)
	path, lockErr := heldLock(t)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	old := lockNow
	lockNow = func() time.Time { return st.ModTime().Add(staleLockAge) }
	t.Cleanup(func() { lockNow = old })
	calls := 0
	fetch := func(ctx context.Context, dir, remote string) error {
		calls++
		if calls == 1 {
			return lockErr
		}
		return nil
	}
	if err := FetchRetry(context.Background(), fetch, recSleep(new([]time.Duration)), "d", "origin"); err != nil {
		t.Fatalf("err = %v, want a lock exactly staleLockAge old to be waited for", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d", calls)
	}
}

func TestFetchRetryStopsWaitingForGitLockWhenContextCancelled(t *testing.T) {
	fastLockWait(t)
	path, lockErr := heldLock(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	fetch := func(ctx context.Context, dir, remote string) error {
		calls++
		if calls == 3 {
			cancel()
		}
		return lockErr
	}
	err := FetchRetry(ctx, fetch, recSleep(new([]time.Duration)), "d", "origin")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want the wait to end at the cancel", calls)
	}
	if !strings.Contains(err.Error(), "stopped while waiting for git lock "+path) {
		t.Fatalf("err = %v, want it to say it was stopped while waiting for %s", err, path)
	}
}

func TestFetchRetryFailsOnGitLockWithoutPath(t *testing.T) {
	fastLockWait(t)
	lockErr := errors.New("Another git process seems to be running in this repository")
	calls := 0
	fetch := func(ctx context.Context, dir, remote string) error { calls++; return lockErr }
	err := FetchRetry(context.Background(), fetch, recSleep(new([]time.Duration)), "d", "origin")
	if err == nil || !errors.Is(err, lockErr) {
		t.Fatalf("err = %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1: a lock without a path is not retried", calls)
	}
	if !strings.Contains(err.Error(), "git lock") || !strings.Contains(err.Error(), "the next pass retries") || strings.Contains(err.Error(), "could not reach") {
		t.Fatalf("err = %v, want it to name the lock and the next pass, not an unreachable remote", err)
	}
}

func TestFetchRetryLockPathResolvesRelativePath(t *testing.T) {
	err := errors.New("fatal: Unable to create '.git/refs/remotes/origin/main.lock': File exists.")
	if got, want := lockPath(err, "/r"), "/r/.git/refs/remotes/origin/main.lock"; got != want {
		t.Fatalf("lockPath = %q, want %q", got, want)
	}
}
