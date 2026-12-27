package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRetryRequestIsConsumedOnce(t *testing.T) {
	t.Parallel()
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
	a, b := open("/work/alpha"), open("/work/beta")
	if _, err := a.RequestRetry(ctx, "g1"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RequestRetry(ctx, "g2"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.RequestRetry(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if reqs, err := a.RetryRequests(ctx); err != nil || len(reqs) != 2 || reqs[0].GoalID != "g1" || !reqs[0].RequestedAt.Equal(fixed) {
		t.Fatalf("RetryRequests of alpha = %+v, %v; want g1 and g2", reqs, err)
	}
	got, err := a.TakeRetryRequests(ctx, func(r RetryRequest) bool { return r.GoalID == "g1" })
	if err != nil || len(got) != 1 || got[0].GoalID != "g1" {
		t.Fatalf("take g1 = %+v, %v; want the g1 request", got, err)
	}
	if again, err := a.TakeRetryRequests(ctx, func(r RetryRequest) bool { return r.GoalID == "g1" }); err != nil || len(again) != 0 {
		t.Fatalf("take g1 again = %+v, %v; want nothing: a request is consumed once", again, err)
	}
	if rest, err := a.TakeRetryRequests(ctx, nil); err != nil || len(rest) != 1 || rest[0].GoalID != "g2" {
		t.Fatalf("take the rest of alpha = %+v, %v; want only g2 (beta's request is not alpha's)", rest, err)
	}
	if reqs, err := b.RetryRequests(ctx); err != nil || len(reqs) != 1 || reqs[0].GoalID != "" {
		t.Fatalf("RetryRequests of beta = %+v, %v; want its request for every goal", reqs, err)
	}
}

func TestTaskRetryRequestRoundTripsWithItsGoalAndTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "mill.db"), Options{Now: func() time.Time { return fixed }, Repo: Repo{Root: "/work/alpha"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	reserveGoal(t, s, 2)
	r, err := s.RequestTaskRetry(ctx, "g1/t1")
	if err != nil {
		t.Fatal(err)
	}
	if r.GoalID != "g1" || r.TaskID != "g1/t1" || r.RepoRoot != "/work/alpha" {
		t.Errorf("RequestTaskRetry = %+v; want goal g1, task g1/t1 of /work/alpha", r)
	}
	if _, err := s.RequestRetry(ctx, "g1"); err != nil {
		t.Fatal(err)
	}
	got, err := s.TakeRetryRequests(ctx, nil)
	if err != nil || len(got) != 2 {
		t.Fatalf("TakeRetryRequests = %+v, %v; want the task request and the goal request", got, err)
	}
	if got[0].GoalID != "g1" || got[0].TaskID != "g1/t1" || !got[0].RequestedAt.Equal(fixed) {
		t.Errorf("task request = %+v; want goal g1, task g1/t1", got[0])
	}
	if got[1].GoalID != "g1" || got[1].TaskID != "" {
		t.Errorf("goal request = %+v; want goal g1 and no task", got[1])
	}
}

func TestTaskRetryRequestRefusesUnknownTaskAndTaskOfAnotherRepository(t *testing.T) {
	t.Parallel()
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
	a, b := open("/work/alpha"), open("/work/beta")
	reserveGoal(t, a, 1)
	_, err := a.RequestTaskRetry(ctx, "g1/nope")
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "g1/nope") || !strings.Contains(err.Error(), "mill status") {
		t.Errorf("unknown task: err = %v; want not found naming the task and what to do", err)
	}
	_, err = b.RequestTaskRetry(ctx, "g1/t0")
	var other *OtherRepoError
	if !errors.As(err, &other) || !strings.Contains(err.Error(), "run this command in that repository") {
		t.Errorf("task of another repository: err = %v; want *OtherRepoError telling where to run", err)
	}
	for _, s := range []*Store{a, b} {
		if reqs, err := s.RetryRequests(ctx); err != nil || len(reqs) != 0 {
			t.Errorf("RetryRequests = %+v, %v; want none: a refused request is not recorded", reqs, err)
		}
	}
}

func TestRetryRequestMigrationKeepsOldRowsWithNoTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	// Migration 53 adds retry_requests.task_id: open the database as the mill just before it.
	const i = 52
	if !migrations[i].Additive {
		t.Fatalf("migration %d is not additive", i+1)
	}
	old, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := old.DB().QueryRow(`SELECT COUNT(*) FROM pragma_table_info('retry_requests') WHERE name = 'task_id'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("retry_requests has task_id before migration %d (%d, %v); want it missing", i+1, n, err)
	}
	if _, err := old.DB().Exec(`INSERT INTO retry_requests (repo_root, goal_id, requested_at) VALUES ('', 'g1', ?), ('', '', ?)`,
		watchTime(fixed), watchTime(fixed)); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s := open(t, path)
	if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("schema version = %d, %v; want %d", v, err, LatestVersion)
	}
	got, err := s.TakeRetryRequests(ctx, nil)
	if err != nil || len(got) != 2 {
		t.Fatalf("TakeRetryRequests after migrating = %+v, %v; want the two old requests", got, err)
	}
	if got[0].GoalID != "g1" || got[0].TaskID != "" || got[1].GoalID != "" || got[1].TaskID != "" {
		t.Errorf("old requests = %+v; want goal g1 and every goal, both with no task", got)
	}
}
