package gitx

import (
	"context"
	"errors"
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

func TestFetchRetryWaitsOutGitLockAndSucceeds(t *testing.T) {
	old := lockWait
	lockWait = time.Millisecond
	defer func() { lockWait = old }()
	lockErr := errors.New("fatal: Unable to create '/r/.git/index.lock': File exists.\n\nAnother git process seems to be running in this repository")
	calls := 0
	var slept []time.Duration
	fetch := func(ctx context.Context, dir, remote string) error {
		calls++
		if calls <= 5 {
			return lockErr
		}
		return nil
	}
	if err := FetchRetry(context.Background(), fetch, recSleep(&slept), "d", "origin"); err != nil {
		t.Fatalf("err = %v", err)
	}
	if calls != 6 || len(slept) != 0 {
		t.Fatalf("calls=%d slept=%v", calls, slept)
	}
}

func TestFetchRetryNamesGitLockWhenItStaysHeld(t *testing.T) {
	old := lockWait
	lockWait = time.Millisecond
	defer func() { lockWait = old }()
	lockErr := errors.New("Another git process seems to be running in this repository")
	fetch := func(ctx context.Context, dir, remote string) error { return lockErr }
	err := FetchRetry(context.Background(), fetch, recSleep(new([]time.Duration)), "d", "origin")
	if err == nil || !errors.Is(err, lockErr) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "git lock") || strings.Contains(err.Error(), "could not reach") {
		t.Fatalf("err = %v, want it to name the lock and not an unreachable remote", err)
	}
}
