package syncer

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// landAnyStatus returns the status of task id.
func landAnyStatus(t *testing.T, o Options, id string) string {
	t.Helper()
	tk, err := o.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk.Status
}

// landAnyLanded reports whether res lists task id landed.
func landAnyLanded(res Result, id string) bool {
	for _, l := range res.Landed {
		if l.TaskID == id {
			return true
		}
	}
	return false
}

func TestSyncLandsMergedTaskSetBackToFailedAfterPublishing(t *testing.T) {
	t.Parallel()
	o, bare, _ := lbFixture(t, []string{"a"}, "a")
	ctx := context.Background()
	// A retry after publishing ran and failed: the published commit stays recorded.
	for _, st := range []string{store.TaskPending, store.TaskRunning, store.TaskFailed} {
		if err := o.Store.SetTaskStatus(ctx, "a", st, "", "retry"); err != nil {
			t.Fatal(err)
		}
	}
	lbMergeIntoRemote(t, o, bare, "a")

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if got := landAnyStatus(t, o, "a"); got != store.TaskLanded || !landAnyLanded(res, "a") {
		t.Fatalf("status = %s, landed = %+v; want a landed", got, res.Landed)
	}
	br, _ := o.Store.GetBranch(ctx, "a")
	if evs := lbLandedEvents(t, o, "a"); len(evs) != 1 || evs[0]["published_sha"] != br.PublishedSHA {
		t.Fatalf("task-landed events = %v", evs)
	}
}

func TestSyncLandsMergedPendingTaskWithPublishedCommit(t *testing.T) {
	t.Parallel()
	o, bare, _ := lbFixture(t, []string{"a"}, "a")
	ctx := context.Background()
	storetest.SetStatus(t, o.Store, "a", store.TaskPending)
	lbMergeIntoRemote(t, o, bare, "a")

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if got := landAnyStatus(t, o, "a"); got != store.TaskLanded || !landAnyLanded(res, "a") {
		t.Fatalf("status = %s, landed = %+v; want a landed", got, res.Landed)
	}
}

func TestSyncLandsMergedRunningTaskOnlyOnceNoAttemptRuns(t *testing.T) {
	t.Parallel()
	o, bare, _ := lbFixture(t, []string{"a"}, "a")
	ctx := context.Background()
	storetest.SetStatus(t, o.Store, "a", store.TaskRunning)
	att, err := o.Store.StartAttempt(ctx, "a", 1, store.RoleImplementer)
	if err != nil {
		t.Fatal(err)
	}
	lbMergeIntoRemote(t, o, bare, "a")

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatalf("sync with a running attempt: %v", err)
	}
	if got := landAnyStatus(t, o, "a"); got != store.TaskRunning || landAnyLanded(res, "a") {
		t.Fatalf("status = %s, landed = %+v; want a left running", got, res.Landed)
	}

	if err := o.Store.FinishAttempt(ctx, att, "failed", budget.Usage{}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	res, err = Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if got := landAnyStatus(t, o, "a"); got != store.TaskLanded || !landAnyLanded(res, "a") {
		t.Fatalf("status = %s, landed = %+v; want a landed once its attempt ended", got, res.Landed)
	}
}

func TestSyncDoesNotLandMergedTaskThatWasNeverPublished(t *testing.T) {
	t.Parallel()
	o, bare, _ := lbFixture(t, nil, "a")
	ctx := context.Background()
	storetest.SetStatus(t, o.Store, "a", store.TaskPending)
	lbMergeIntoRemote(t, o, bare, "a")

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if got := landAnyStatus(t, o, "a"); got != store.TaskPending || landAnyLanded(res, "a") {
		t.Fatalf("status = %s, landed = %+v; want a left pending", got, res.Landed)
	}
}
