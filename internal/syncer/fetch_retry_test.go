package syncer

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
)

// sfrSleeps returns a Sleep that records its calls instead of waiting.
func sfrSleeps(n *int) func(ctx context.Context, d time.Duration) error {
	return func(ctx context.Context, d time.Duration) error {
		*n++
		return nil
	}
}

// sfrWantUnreachable fails the test unless err says the remote could not be reached and the next
// pass retries, without telling the user to check the remote.
func sfrWantUnreachable(t *testing.T, err error) {
	t.Helper()
	msg := err.Error()
	if !strings.Contains(msg, "could not reach remote origin") || !strings.Contains(msg, "the next pass retries") {
		t.Errorf("error = %q, want it to say the remote could not be reached and the next pass retries", msg)
	}
	if strings.Contains(msg, "check the remote") {
		t.Errorf("error = %q, must not say 'check the remote'", msg)
	}
}

// sfrMerged is smSetup with p published and merged, and a fetch before every re-check, so that
// the sync re-checks p before landing it.
func sfrMerged(t *testing.T) *smEnv {
	t.Helper()
	e := smSetup(t)
	e.o.MergeRecheckInterval = -1
	e.smPublish(t, "p")
	e.smMerge(t, "review/"+e.ids["p"], "main")
	return e
}

func TestSyncFetchRetrySucceedsAfterOneFailure(t *testing.T) {
	t.Parallel()
	e := smSetup(t)
	var fetches, sleeps int
	e.o.PassFetch = func(ctx context.Context, dir, remote string) error {
		fetches++
		if fetches == 1 {
			return errors.New("connection reset")
		}
		return gitx.Fetch(ctx, dir, remote)
	}
	e.o.Sleep = sfrSleeps(&sleeps)

	if _, err := Sync(context.Background(), e.o); err != nil {
		t.Fatalf("sync: %v\n%s", err, e.out)
	}
	if sleeps != 1 {
		t.Errorf("sleeps = %d, want 1", sleeps)
	}
}

func TestSyncFetchRetryReportsUnreachableRemote(t *testing.T) {
	t.Parallel()
	e := smSetup(t)
	var sleeps int
	e.o.PassFetch = func(ctx context.Context, dir, remote string) error { return errors.New("connection reset") }
	e.o.Sleep = sfrSleeps(&sleeps)

	_, err := Sync(context.Background(), e.o)
	if err == nil {
		t.Fatalf("sync succeeded with an unreachable remote")
	}
	sfrWantUnreachable(t, err)
	if sleeps == 0 {
		t.Errorf("no sleep between attempts")
	}
}

func TestSyncFetchRetryRecheckSucceedsAfterOneFailure(t *testing.T) {
	t.Parallel()
	e := sfrMerged(t)
	var fetches, sleeps int
	e.o.Fetch = func(ctx context.Context, dir, remote string) error {
		fetches++
		if fetches == 1 {
			return errors.New("connection reset")
		}
		return gitx.Fetch(ctx, dir, remote)
	}
	e.o.Sleep = sfrSleeps(&sleeps)

	res, err := Sync(context.Background(), e.o)
	if err != nil {
		t.Fatalf("sync: %v\n%s", err, e.out)
	}
	if !raceLanded(res, e.ids["p"]) {
		t.Errorf("landed = %+v, want %s\n%s", res.Landed, e.ids["p"], e.out)
	}
	if sleeps != 1 {
		t.Errorf("sleeps = %d, want 1", sleeps)
	}
}

func TestSyncFetchRetryRecheckReportsUnreachableRemote(t *testing.T) {
	t.Parallel()
	e := sfrMerged(t)
	var sleeps int
	e.o.Fetch = func(ctx context.Context, dir, remote string) error { return errors.New("connection reset") }
	e.o.Sleep = sfrSleeps(&sleeps)

	res, err := Sync(context.Background(), e.o)
	if err == nil {
		t.Fatalf("sync succeeded although the re-check could not fetch\n%s", e.out)
	}
	sfrWantUnreachable(t, err)
	if !strings.Contains(err.Error(), "to re-check "+e.ids["p"]) {
		t.Errorf("error = %q, want it to name the re-check of %s", err, e.ids["p"])
	}
	if raceLanded(res, e.ids["p"]) {
		t.Errorf("landed %s without a re-check", e.ids["p"])
	}
	if sleeps != gitx.FetchAttempts-1 {
		t.Errorf("sleeps = %d, want %d", sleeps, gitx.FetchAttempts-1)
	}
}
