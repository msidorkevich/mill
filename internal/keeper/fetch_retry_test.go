package keeper

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/testenv"
)

// kfrWaitingGate is a gate command that stays running until fetched exists. The fetch under test
// comes from the merge watcher, which runs only while the gate does, so the gate must outlast it.
func kfrWaitingGate(t *testing.T) (cmd, fetched string) {
	t.Helper()
	fetched = filepath.Join(t.TempDir(), "fetched")
	return "until [ -e '" + fetched + "' ]; do sleep 0.01; done", fetched
}

// kfrFlaky makes the fetch of e's combined check fail failures times with an ssh error, creates
// the file fetched (unless empty) once a fetch succeeded, and returns a counter of the sleeps
// between attempts (a no-op sleep).
func kfrFlaky(e *cmsEnv, failures int32, fetched string) *atomic.Int32 {
	var calls, sleeps atomic.Int32
	e.o.Fetch = func(ctx context.Context, dir, remote string) error {
		if calls.Add(1) <= failures {
			return errors.New("ssh: connect to host github.com port 22: Connection timed out")
		}
		if err := gitx.Fetch(ctx, dir, remote); err != nil || fetched == "" {
			return err
		}
		return os.WriteFile(fetched, nil, 0o644)
	}
	e.o.Sleep = func(context.Context, time.Duration) error {
		sleeps.Add(1)
		return nil
	}
	return &sleeps
}

func TestKeeperFetchRetryCombinedCheckSucceedsAfterOneFailure(t *testing.T) {
	t.Parallel()
	gateCmd, fetched := kfrWaitingGate(t)
	e := cmsSetup(t, gateCmd, nil)
	sleeps := kfrFlaky(e, 1, fetched)
	// The context ends a combined check whose gate would otherwise wait forever because the
	// expected fetch never came; only the test binary's deadline bounds it.
	ctx := testenv.HangContext(t)
	res, err := Combined(ctx, e.o)
	if err != nil || !res.Passed {
		t.Fatalf("Combined = %+v, %v; want a green check after the retried fetch\n%s", res, err, e.out)
	}
	if n := sleeps.Load(); n != 1 {
		t.Fatalf("sleeps = %d, want 1", n)
	}
}

func TestKeeperFetchRetryCombinedCheckReportsUnreachableRemote(t *testing.T) {
	t.Parallel()
	// The gate blocks until the failed check cancels it.
	gateCmd, _ := probeMergeBlockingGate(t)
	e := cmsSetup(t, gateCmd, nil)
	sleeps := kfrFlaky(e, 1000, "")
	// The context ends a combined check whose gate would otherwise wait forever because the
	// expected fetch never came; only the test binary's deadline bounds it.
	ctx := testenv.HangContext(t)
	_, err := Combined(ctx, e.o)
	if err == nil {
		t.Fatalf("Combined succeeded though the remote was unreachable\n%s", e.out)
	}
	for _, want := range []string{"fetch origin", "could not reach", "the next pass retries", "ssh: connect to host"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "check the remote") {
		t.Errorf("error %q still says to check the remote", err)
	}
	if n := sleeps.Load(); n != gitx.FetchAttempts-1 {
		t.Fatalf("sleeps = %d, want %d", n, gitx.FetchAttempts-1)
	}
}

func TestKeeperFetchRetryPassMergeRecheckSucceedsAfterOneFailure(t *testing.T) {
	t.Parallel()
	e := mergeRecheckCISetup(t, false, 2*time.Minute, nil)
	var calls, sleeps atomic.Int32
	e.o.Fetch = func(ctx context.Context, dir, remote string) error {
		if calls.Add(1) == 1 {
			return errors.New("ssh: connect to host github.com port 22")
		}
		return gitx.Fetch(ctx, dir, remote)
	}
	e.o.Sleep = func(context.Context, time.Duration) error {
		sleeps.Add(1)
		return nil
	}
	if _, err := Pass(context.Background(), e.o); err != nil {
		t.Fatalf("Pass: %v\n%s", err, e.out)
	}
	if n := sleeps.Load(); n != 1 {
		t.Fatalf("sleeps = %d, want 1", n)
	}
}

// The sync's first fetch always runs gitx.Fetch, never the keeper's Fetch: with origin missing
// until the first sleep, only a Sleep passed to the sync can make the pass succeed.
func TestKeeperFetchRetryPassHandsSleepToTheSync(t *testing.T) {
	t.Parallel()
	e := mergeRecheckCISetup(t, false, 0, nil)
	root := e.o.Paths.Root
	url := strings.TrimSpace(git(t, root, "remote", "get-url", "origin"))
	git(t, root, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing.git"))
	var sleeps, fetchesAtSleep atomic.Int32
	e.o.Sleep = func(ctx context.Context, _ time.Duration) error {
		sleeps.Add(1)
		fetchesAtSleep.Add(e.fetches.Load())
		_, err := gitx.Run(ctx, root, "remote", "set-url", "origin", url)
		return err
	}
	if _, err := Pass(context.Background(), e.o); err != nil {
		t.Fatalf("Pass: %v; want the sync's retried fetch to succeed\n%s", err, e.out)
	}
	if n := sleeps.Load(); n != 1 {
		t.Fatalf("sleeps = %d, want 1 (between the sync's fetch attempts)", n)
	}
	if n := fetchesAtSleep.Load(); n != 0 {
		t.Fatalf("the keeper fetched %d times before the sleep, want the sync's own fetch to be the one retried", n)
	}
}
