package reconcile_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// republishB publishes the stack, moves b's head and returns the Republish of b that Decide
// takes on a fresh snapshot: it was decided on a's review branch being open.
func republishB(t *testing.T, f *stack) reconcile.Action {
	t.Helper()
	f.publishBoth(t)
	f.moveHead(t, f.b.TaskID, "b2.txt")
	a := find(t, reconcile.Decide(f.read(t)), f.b.TaskID)
	if a.Kind != reconcile.Republish || len(a.Expect.Parents) != 1 || a.Expect.Parents[0].Forge != reconcile.ForgeOpen {
		t.Fatalf("decided %+v, want a republish of b decided on an open parent review", a)
	}
	return a
}

func recheck(t *testing.T, f *stack, a reconcile.Action, meanwhile func()) reconcile.Verdict {
	t.Helper()
	f.d.BeforeAct = func(got reconcile.Action) {
		if got.TaskID != a.TaskID || got.Kind != a.Kind {
			t.Errorf("BeforeAct got %s %s, want %s %s", got.Kind, got.TaskID, a.Kind, a.TaskID)
		}
		if meanwhile != nil {
			meanwhile()
		}
	}
	v, err := reconcile.Recheck(context.Background(), f.d, a)
	if err != nil {
		t.Fatalf("Recheck: %v", err)
	}
	return v
}

func wantStale(t *testing.T, v reconcile.Verdict, reason string) {
	t.Helper()
	if !v.Stale() || !strings.Contains(v.Reason, reason) {
		t.Fatalf("verdict = %+v, want stale for %q", v, reason)
	}
}

func TestRecheckProceedsWhenNothingChanged(t *testing.T) {
	f := newStack(t)
	a := republishB(t, f)
	if v := recheck(t, f, a, nil); v != reconcile.Proceed {
		t.Fatalf("verdict = %+v, want Proceed", v)
	}
}

func TestRecheckStaleWhenStatusChanged(t *testing.T) {
	f := newStack(t)
	a := republishB(t, f)
	v := recheck(t, f, a, func() { storetest.SetStatus(t, f.d.Store, f.b.TaskID, store.TaskBlocked) })
	wantStale(t, v, "status changed from published to blocked")
}

func TestRecheckStaleWhenHeadMoved(t *testing.T) {
	f := newStack(t)
	a := republishB(t, f)
	v := recheck(t, f, a, func() { f.moveHead(t, f.b.TaskID, "b3.txt") })
	wantStale(t, v, "head moved")
}

func TestRecheckStaleWhenTaskMerged(t *testing.T) {
	f := newStack(t)
	a := republishB(t, f)
	f.d.MergeRecheckInterval = -1 // fetch before the re-check, so the merge is seen
	v := recheck(t, f, a, func() { f.mergeReview(t, f.b.TaskID) })
	wantStale(t, v, "merged into main")
}

func TestRecheckStaleWhenParentMergedOnForge(t *testing.T) {
	f := newStack(t)
	a := republishB(t, f)
	v := recheck(t, f, a, func() { f.mergeReview(t, f.a.TaskID) })
	wantStale(t, v, "is now merged")
}

func TestRecheckStaleWhenParentReviewVanished(t *testing.T) {
	f := newStack(t)
	a := republishB(t, f)
	v := recheck(t, f, a, func() { git(t, f.bare, "update-ref", "-d", "refs/heads/review/"+f.a.TaskID) })
	wantStale(t, v, "is now gone")
}

func TestRecheckStaleWhenParentStatusChanged(t *testing.T) {
	f := newStack(t)
	a := republishB(t, f)
	v := recheck(t, f, a, func() { storetest.SetStatus(t, f.d.Store, f.a.TaskID, store.TaskLanded) })
	wantStale(t, v, "dependency "+f.a.TaskID+" changed from published to landed")
}

func TestRecheckErrorsWhenFetchFails(t *testing.T) {
	f := newStack(t)
	a := republishB(t, f)
	f.d.MergeRecheckInterval = -1
	f.fetchErr = errors.New("remote unreachable")
	v, err := reconcile.Recheck(context.Background(), f.d, a)
	if err == nil || !strings.Contains(err.Error(), "remote unreachable") || v == reconcile.Proceed {
		t.Fatalf("Recheck = %+v, %v; want an error naming the fetch failure", v, err)
	}
	if msg := err.Error(); !strings.Contains(msg, "could not reach remote origin") || !strings.Contains(msg, "the next pass retries") || strings.Contains(msg, "check the remote") {
		t.Errorf("error = %q, want it to say the remote could not be reached and the next pass retries", msg)
	}
	if f.fetches != gitx.FetchAttempts || f.sleeps != gitx.FetchAttempts-1 {
		t.Errorf("fetches = %d, sleeps = %d, want %d and %d", f.fetches, f.sleeps, gitx.FetchAttempts, gitx.FetchAttempts-1)
	}
}

func TestRecheckRetriesFetchThatFailsOnce(t *testing.T) {
	f := newStack(t)
	a := republishB(t, f)
	f.d.MergeRecheckInterval = -1
	fetch := f.d.Fetch
	f.d.Fetch = func(ctx context.Context, dir, remote string) error {
		f.fetchErr = nil
		if f.fetches == 0 {
			f.fetchErr = errors.New("connection reset")
		}
		return fetch(ctx, dir, remote)
	}
	if v := recheck(t, f, a, nil); v != reconcile.Proceed {
		t.Fatalf("verdict = %+v, want Proceed", v)
	}
	if f.fetches != 2 || f.sleeps != 1 {
		t.Errorf("fetches = %d, sleeps = %d, want 2 and 1", f.fetches, f.sleeps)
	}
}

func TestRecheckErrorsWhenRemoteCannotBeRead(t *testing.T) {
	f := newStack(t)
	a := republishB(t, f)
	git(t, f.root, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing.git"))
	v, err := reconcile.Recheck(context.Background(), f.d, a)
	if err == nil || v == reconcile.Proceed {
		t.Fatalf("Recheck = %+v, %v; want an error: the parent's review branch cannot be read", v, err)
	}
}

func TestRecheckErrorsWhenForgeQueryFails(t *testing.T) {
	f := newStack(t)
	a := republishB(t, f)
	f.d.Cfg.Status = `cat >/dev/null; echo "forge unreachable"; exit 2`
	v, err := reconcile.Recheck(context.Background(), f.d, a)
	if err == nil || v == reconcile.Proceed {
		t.Fatalf("Recheck = %+v, %v; want an error: the forge cannot be asked", v, err)
	}
}

func TestRecheckFetchesOncePerInterval(t *testing.T) {
	f := newStack(t)
	a := republishB(t, f) // Read counts the caller's fetch
	for i := 0; i < 2; i++ {
		if v := recheck(t, f, a, nil); v != reconcile.Proceed {
			t.Fatalf("verdict = %+v, want Proceed", v)
		}
	}
	if f.fetches != 0 {
		t.Fatalf("fetched %d times right after the snapshot, want 0", f.fetches)
	}
	f.now = f.now.Add(reconcile.DefaultMergeRecheckInterval + time.Second)
	for i := 0; i < 2; i++ {
		recheck(t, f, a, nil)
	}
	if f.fetches != 1 {
		t.Fatalf("fetched %d times once the snapshot's fetch went stale, want 1", f.fetches)
	}
}
