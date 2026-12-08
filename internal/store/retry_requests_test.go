package store

import (
	"context"
	"path/filepath"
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
