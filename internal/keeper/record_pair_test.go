package keeper

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

func TestCombinedGreenClearsReasonRecordedForPair(t *testing.T) {
	t.Parallel()
	// a and b are red together; b's later commit removes b.txt, after which they are green.
	e := combinedSetup(t, "! { test -f a.txt && test -f b.txt; }", []string{"a", "b"}, nil)
	ctx := context.Background()
	a, b := e.ids[0], e.ids[1]
	storetest.SetStatus(t, e.o.Store, a, store.TaskPublished)
	res, err := Combined(ctx, e.o)
	if err != nil {
		t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
	}
	if res.Passed || res.Partner == "" {
		t.Fatalf("first check = %+v, want a red pair\nlog:\n%s", res, e.out)
	}
	for _, id := range []string{a, b} {
		task, err := e.o.Store.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(task.Reason, "combined check: merged together with") {
			t.Fatalf("%s reason after the red check = %q, want the pair reason", id, task.Reason)
		}
	}

	br, err := e.o.Store.GetBranch(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	git(t, br.Worktree, "rm", "-q", "b.txt")
	git(t, br.Worktree, "commit", "-q", "-m", "drop b.txt")
	br.HeadSHA = git(t, br.Worktree, "rev-parse", "HEAD")
	br.GateSHA = br.HeadSHA
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	res, err = Combined(ctx, e.o)
	if err != nil {
		t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
	}
	if !res.Passed || res.Cached {
		t.Fatalf("second check = %+v, want a green run\nlog:\n%s", res, e.out)
	}
	for id, status := range map[string]string{a: store.TaskPublished, b: store.TaskVerified} {
		task, err := e.o.Store.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if task.Status != status || task.Reason != "" {
			t.Errorf("%s after the green check: status %s, reason %q; want %s with no reason", id, task.Status, task.Reason, status)
		}
	}
}

func TestCombinedGreenKeepsReasonsItDidNotWrite(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	ctx := context.Background()
	if err := e.o.Store.SetTaskReason(ctx, e.ids[0], "published as PR 7"); err != nil {
		t.Fatal(err)
	}
	res, err := Combined(ctx, e.o)
	if err != nil || !res.Passed {
		t.Fatalf("Combined = %+v, %v; want green\nlog:\n%s", res, err, e.out)
	}
	task, err := e.o.Store.GetTask(ctx, e.ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if task.Reason != "published as PR 7" {
		t.Fatalf("reason = %q, want the reason the check did not write", task.Reason)
	}
}
