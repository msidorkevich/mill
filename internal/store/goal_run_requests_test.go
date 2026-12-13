package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func openGoalRunRepos(t *testing.T) (a, b *Store) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	open := func(root string) *Store {
		s, err := Open(ctx, path, Options{Now: func() time.Time { return fixed }, Repo: Repo{Root: root}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	return open("/work/alpha"), open("/work/beta")
}

func TestGoalRunRequestIsListedForItsRunOnlyAndTakenOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, _ := openGoalRunRepos(t)
	if _, err := a.RequestGoalRun(ctx, "g1", "run1"); err != nil {
		t.Fatal(err)
	}
	if got, err := a.GoalRunRequests(ctx, "run2"); err != nil || len(got) != 0 {
		t.Fatalf("GoalRunRequests(run2) = %+v, %v; want none", got, err)
	}
	got, err := a.GoalRunRequests(ctx, "run1")
	if err != nil || len(got) != 1 || got[0].GoalID != "g1" || !got[0].RequestedAt.Equal(fixed) {
		t.Fatalf("GoalRunRequests(run1) = %+v, %v; want g1", got, err)
	}
	if again, _ := a.GoalRunRequests(ctx, "run1"); len(again) != 1 {
		t.Fatalf("listing consumed the request: %+v", again)
	}
	taken, stale, err := a.TakeGoalRunRequests(ctx, "run1")
	if err != nil || len(taken) != 1 || len(stale) != 0 {
		t.Fatalf("take = %+v, %+v, %v; want one taken", taken, stale, err)
	}
	taken, stale, err = a.TakeGoalRunRequests(ctx, "run1")
	if err != nil || len(taken) != 0 || len(stale) != 0 {
		t.Fatalf("second take = %+v, %+v, %v; want nothing", taken, stale, err)
	}
}

func TestGoalRunRequestOfAnotherRunIsStaleAndDeleted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, _ := openGoalRunRepos(t)
	for _, r := range [][2]string{{"g1", "old"}, {"g2", "cur"}} {
		if _, err := a.RequestGoalRun(ctx, r[0], r[1]); err != nil {
			t.Fatal(err)
		}
	}
	taken, stale, err := a.TakeGoalRunRequests(ctx, "cur")
	if err != nil || len(taken) != 1 || taken[0].GoalID != "g2" || len(stale) != 1 || stale[0].GoalID != "g1" {
		t.Fatalf("take = %+v, %+v, %v; want g2 taken and g1 stale", taken, stale, err)
	}
	if left, _ := a.GoalRunRequests(ctx, "old"); len(left) != 0 {
		t.Fatalf("stale request not deleted: %+v", left)
	}
}

func TestGoalRunRequestOfAnotherRepositoryIsNeitherTakenNorStale(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, b := openGoalRunRepos(t)
	if _, err := b.RequestGoalRun(ctx, "g1", "run1"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.RequestGoalRun(ctx, "g2", "other"); err != nil {
		t.Fatal(err)
	}
	taken, stale, err := a.TakeGoalRunRequests(ctx, "run1")
	if err != nil || len(taken) != 0 || len(stale) != 0 {
		t.Fatalf("alpha take = %+v, %+v, %v; want nothing", taken, stale, err)
	}
	if got, _ := b.GoalRunRequests(ctx, "run1"); len(got) != 1 {
		t.Fatalf("beta lost its request: %+v", got)
	}
	if got, _ := b.GoalRunRequests(ctx, "other"); len(got) != 1 {
		t.Fatalf("beta lost its other request: %+v", got)
	}
}

func TestGoalRunRequestDuplicateAddsNoRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, _ := openGoalRunRepos(t)
	first, err := a.RequestGoalRun(ctx, "g1", "run1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := a.RequestGoalRun(ctx, "g1", "run1")
	if err != nil || second.ID != first.ID {
		t.Fatalf("duplicate = %+v, %v; want the existing request %+v", second, err, first)
	}
	var n int
	if err := a.DB().QueryRow(`SELECT count(*) FROM goal_run_requests`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows = %d, %v; want 1", n, err)
	}
}

func TestGoalRunRequestCloseWithNoRequestsClosesTheRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, b := openGoalRunRepos(t)
	if pending, err := a.CloseGoalRun(ctx, "run1"); err != nil || len(pending) != 0 {
		t.Fatalf("close = %+v, %v; want none pending", pending, err)
	}
	if _, err := a.RequestGoalRun(ctx, "g1", "run1"); !errors.Is(err, ErrGoalRunClosed) {
		t.Fatalf("request after close err = %v; want ErrGoalRunClosed", err)
	}
	var n int
	if err := a.DB().QueryRow(`SELECT count(*) FROM goal_run_requests`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows = %d, %v; want none inserted", n, err)
	}
	if _, err := b.RequestGoalRun(ctx, "g1", "run1"); err != nil {
		t.Fatalf("another repository's request for the same run ID: %v", err)
	}
}

func TestGoalRunRequestCloseWithOpenRequestLeavesTheRunOpen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, _ := openGoalRunRepos(t)
	if _, err := a.RequestGoalRun(ctx, "g1", "run1"); err != nil {
		t.Fatal(err)
	}
	pending, err := a.CloseGoalRun(ctx, "run1")
	if err != nil || len(pending) != 1 || pending[0].GoalID != "g1" {
		t.Fatalf("close = %+v, %v; want the open request", pending, err)
	}
	if got, _ := a.GoalRunRequests(ctx, "run1"); len(got) != 1 {
		t.Fatalf("close deleted the request: %+v", got)
	}
	if _, err := a.RequestGoalRun(ctx, "g2", "run1"); err != nil {
		t.Fatalf("run closed despite pending request: %v", err)
	}
}
