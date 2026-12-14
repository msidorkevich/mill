//go:build unix

package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// joinSetup opens the dashboard over actStore, polling every millisecond, with goal g1
// selected in the Goals pane. It returns the store too, to read the recorded requests.
func joinSetup(t *testing.T) (*actRig, *store.Store) {
	t.Helper()
	s := actStore(t)
	r := actModel(t, s)
	r.m.opts.PollInterval = time.Millisecond
	actSelectGoal(t, r, "g1")
	return r, s
}

// joinHold takes the run lock of the dashboard's repository for sc in-process, as a running
// `mill run` would, until the test ends.
func joinHold(t *testing.T, r *actRig, sc runlock.Scope) *runlock.Lock {
	t.Helper()
	path := r.m.opts.Paths.RunLock
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := runlock.AcquireScoped(path, sc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	})
	return lock
}

// joinRequests returns the open goal run requests of runID.
func joinRequests(t *testing.T, s *store.Store, runID string) []store.GoalRunRequest {
	t.Helper()
	rows, err := s.GoalRunRequests(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestRunGoalKeyJoinRequestsGoalFromGoalLimitedRun(t *testing.T) {
	t.Parallel()
	r, s := joinSetup(t)
	lock := joinHold(t, r, runlock.Scope{Goal: "g99"})
	drain(r.m, press(r.m, "R"))
	scopeNoDetached(t, r.f)
	rows := joinRequests(t, s, lock.RunID())
	if len(rows) != 1 || rows[0].GoalID != "g1" || rows[0].RunID != lock.RunID() {
		t.Errorf("requests = %+v, want one for g1 under run %s", rows, lock.RunID())
	}
	scopeWantLine(t, r.m, fmt.Sprintf("goal g1 requested: the running mill run g99 (pid %d) takes it up and runs it with its own goals; follow it with mill watch", os.Getpid()))
}

func TestRunGoalKeyJoinJoinedGoalIsCovered(t *testing.T) {
	t.Parallel()
	r, s := joinSetup(t)
	lock := joinHold(t, r, runlock.Scope{Goal: "g99"})
	if err := lock.Join("g1"); err != nil {
		t.Fatal(err)
	}
	ls, err := runLockScope(r.m.opts.Paths, "g1")
	if err != nil || ls.state != lockCovered {
		t.Fatalf("runLockScope = %+v, %v; want covered", ls, err)
	}
	drain(r.m, press(r.m, "R"))
	scopeNoDetached(t, r.f)
	if rows := joinRequests(t, s, lock.RunID()); len(rows) != 0 {
		t.Errorf("requests = %+v, want none for a joined goal", rows)
	}
	scopeWantLine(t, r.m, fmt.Sprintf("mill run (pid %d) already runs g1", os.Getpid()))
}

func TestRunGoalKeyJoinSKeepsHolderMessage(t *testing.T) {
	t.Parallel()
	r, s := joinSetup(t)
	lock := joinHold(t, r, runlock.Scope{Goal: "g99"})
	drain(r.m, press(r.m, "S"))
	scopeNoDetached(t, r.f)
	if rows := joinRequests(t, s, lock.RunID()); len(rows) != 0 {
		t.Errorf("requests = %+v, want none", rows)
	}
	scopeWantLine(t, r.m, fmt.Sprintf("mill run g99 (pid %d) holds the run lock: stop it, or wait for it to end, then press S to run every goal", os.Getpid()))
}

func TestRunGoalKeyJoinTaskHolderShowsOtherLineAndRecordsNothing(t *testing.T) {
	t.Parallel()
	r, s := joinSetup(t)
	lock := joinHold(t, r, runlock.Scope{Task: "g99/a"})
	drain(r.m, press(r.m, "R"))
	scopeNoDetached(t, r.f)
	if rows := joinRequests(t, s, lock.RunID()); len(rows) != 0 {
		t.Errorf("requests = %+v, want none", rows)
	}
	scopeWantLine(t, r.m, fmt.Sprintf("mill task run g99/a (pid %d) holds the run lock and runs only g99/a: g1 starts when it ends, or stop it and press S to run every goal", os.Getpid()))
}

func TestRunGoalKeyJoinEndingHolderRefusesAndRecordsNothing(t *testing.T) {
	t.Parallel()
	r, s := joinSetup(t)
	lock := joinHold(t, r, runlock.Scope{Goal: "g99"})
	if _, err := s.CloseGoalRun(context.Background(), lock.RunID()); err != nil {
		t.Fatal(err)
	}
	drain(r.m, press(r.m, "R"))
	scopeNoDetached(t, r.f)
	if rows := joinRequests(t, s, lock.RunID()); len(rows) != 0 {
		t.Errorf("requests = %+v, want none", rows)
	}
	want := fmt.Sprintf("✗ run g1: the running mill run g99 (pid %d) is finishing and takes no more goals; run mill run g1 (or press R) again once it has exited", os.Getpid())
	if got := actStatus(r.m); got != want {
		t.Errorf("status line = %q, want %q\n%s", got, want, screen(r.m))
	}
}
