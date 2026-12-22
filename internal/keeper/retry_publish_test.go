package keeper

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// retryPubSetup is the keeper env with its task approved and blocked because its publish was
// refused for cause.
func retryPubSetup(t *testing.T, cause string) *env {
	t.Helper()
	e := setupWith(t, "true", runner.Script{})
	ctx := context.Background()
	if err := e.o.Store.ApproveTask(ctx, taskID, 1); err != nil {
		t.Fatal(err)
	}
	if err := e.o.Store.BlockPublishCause(ctx, taskID, 0, "publish refused: main moved", cause); err != nil {
		t.Fatal(err)
	}
	return e
}

// retryPubItems is the queued and running retry-held keeper work of the task.
func retryPubItems(t *testing.T, s *store.Store) []store.KeeperWork {
	t.Helper()
	q, err := s.KeeperWorkQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []store.KeeperWork
	for _, w := range q {
		if w.Kind == store.KeeperWorkRetryHeld && w.TaskID == taskID {
			out = append(out, w)
		}
	}
	return out
}

// retryPubAction decides the env's snapshot and returns the action for the task, with the
// executor of a keeper pass over it.
func retryPubAction(t *testing.T, e *env) (reconcile.Action, *executor, *Result) {
	t.Helper()
	ctx := context.Background()
	git(t, e.root, "fetch", "-q", "origin")
	d := reconcile.Deps{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, MergeRecheckInterval: -1,
		DetectMerge: func(context.Context, string) (string, string, error) { return "", "", nil }}
	s, err := reconcile.Read(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range reconcile.Decide(s) {
		if a.TaskID == taskID {
			res := &Result{}
			k := &keeper{Options: e.o, upstream: e.o.Cfg.Remote + "/" + e.o.Cfg.BaseBranch, res: res}
			return a, newExecutor(k, nil, d), res
		}
	}
	t.Fatalf("no action decided for %s", taskID)
	return reconcile.Action{}, nil, nil
}

func TestRetryPubQueuesOneRetryHeldItemAcrossPasses(t *testing.T) {
	t.Parallel()
	e := retryPubSetup(t, store.PublishBlockBaseMoved)
	for pass := 1; pass <= 2; pass++ {
		res, err := Pass(context.Background(), e.o)
		if err != nil {
			t.Fatalf("pass %d: %v\n%s", pass, err, e.out)
		}
		items := retryPubItems(t, e.o.Store)
		if len(items) != 1 {
			t.Fatalf("pass %d: retry-held items = %+v, want exactly one\n%s", pass, items, e.out)
		}
		if items[0].Reason != "retry: publish refused after the base moved" || items[0].State != store.KeeperWorkQueued {
			t.Errorf("pass %d: item = %+v, want a queued retry for the refused publish", pass, items[0])
		}
		var got []QueuedWork
		for _, q := range res.Queued {
			if q.Kind == store.KeeperWorkRetryHeld {
				got = append(got, q)
			}
		}
		if len(got) != 1 || got[0].ID != items[0].ID || got[0].Queued != (pass == 1) {
			t.Errorf("pass %d: result queued = %+v, want item %d (newly queued: %t)", pass, got, items[0].ID, pass == 1)
		}
	}
	if tk, err := e.o.Store.GetTask(context.Background(), taskID); err != nil || tk.Status != store.TaskBlocked {
		t.Errorf("task = %+v (%v), want it left blocked for the queued retry", tk.Status, err)
	}
}

func TestRetryPubLeavesOtherPublishBlocksUnqueued(t *testing.T) {
	t.Parallel()
	e := retryPubSetup(t, "")
	if _, err := Pass(context.Background(), e.o); err != nil {
		t.Fatalf("pass: %v\n%s", err, e.out)
	}
	if items := retryPubItems(t, e.o.Store); len(items) != 0 {
		t.Errorf("retry-held items = %+v, want none", items)
	}
}

func TestRetryPubLeavesTaskNoLongerBlockedWhenActionRuns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, change := range map[string]func(t *testing.T, s *store.Store){
		"unblocked": func(t *testing.T, s *store.Store) {
			if err := s.RestorePublishBlocked(ctx, taskID); err != nil {
				t.Fatal(err)
			}
		},
		"other cause": func(t *testing.T, s *store.Store) {
			if err := s.BlockPublish(ctx, taskID, 0, "publish failed: push rejected"); err != nil {
				t.Fatal(err)
			}
		},
	} {
		e := retryPubSetup(t, store.PublishBlockBaseMoved)
		a, x, res := retryPubAction(t, e)
		if a.Kind != reconcile.RetryPublish {
			t.Fatalf("%s: action = %+v, want a retry-publish", name, a)
		}
		change(t, e.o.Store)
		if err := x.RetryPublish(ctx, a); err != nil {
			t.Fatalf("%s: RetryPublish: %v", name, err)
		}
		if items := retryPubItems(t, e.o.Store); len(items) != 0 {
			t.Errorf("%s: retry-held items = %+v, want none", name, items)
		}
		if len(res.Skipped) != 1 || res.Skipped[0].TaskID != taskID {
			t.Errorf("%s: skipped = %+v, want the task", name, res.Skipped)
		}
	}
}
