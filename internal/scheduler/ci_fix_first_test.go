package scheduler

import (
	"context"
	"slices"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// ciFixFirst runs a goal of three ready tasks with max_parallel 2 and the given max_in_flight
// (and live limits when live is set). Once two implementers run, held on their release
// channels, a ci-fix item is queued; claimed says whether the run is expected to claim it
// while it waits for a slot. The third task must wait naming the CI fix, and releasing one
// implementer must start the ci-fix item and not the task, which starts only once the ci-fix
// item ended.
func ciFixFirst(t *testing.T, maxInFlight int, live, claimed bool) {
	t.Helper()
	s, g := newGoal(t, task{id: "k"}, task{id: "a"}, task{id: "b"}, task{id: "c"})
	k := store.TaskID(g, "k")
	ids := []string{store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")}
	ctx := context.Background()
	for _, st := range []string{store.TaskRunning, store.TaskVerified} {
		if err := s.SetTaskStatus(ctx, k, st, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	f := newFake(s, ids...)
	kw := newFakeKeeperWork(s)
	sch := &Scheduler{Store: s, MaxParallel: 2, MaxInFlight: maxInFlight, RunTask: f.run, Sleep: pollSleep}
	if live {
		// Live limits make the run poll while max_in_flight is reached, so the held task's
		// wait reason follows the queue before a slot frees.
		sch.Limits = func() (int, int, int) { return 2, maxInFlight, 0 }
	}
	ch := make(chan runAllResult, 1)
	go func() {
		r, err := sch.Run(ctx, RunOptions{Goal: g, KeeperWork: kw})
		ch <- runAllResult{r, err}
	}()

	first, second := f.waitStart(t), f.waitStart(t)
	i := slices.IndexFunc(ids, func(id string) bool { return id != first && id != second })
	held := ids[i]
	id := kwQueue(t, s, store.KeeperWorkCIFix, k)
	want := "waiting: CI fix of " + k + " takes the next agent slot"
	testenv.Eventually(t, "the ready task to wait for the CI fix", func() bool {
		return status(t, s, held).WaitReason == want
	})
	wantState := store.KeeperWorkQueued
	if claimed {
		wantState = store.KeeperWorkRunning
	}
	if got := kwItem(t, s, id); got.State != wantState {
		t.Fatalf("ci-fix item = %s while both slots are held, want %s", got.State, wantState)
	}

	// One implementer ends and frees its slot: the ci-fix item takes it.
	f.release[first] <- store.TaskVerified
	if got := kw.waitStart(t); got.ID != id {
		t.Fatalf("started keeper work %d, want %d", got.ID, id)
	}
	f.noStart(t)
	if got := status(t, s, held); got.Status != store.TaskPending {
		t.Fatalf("%s = %s once the ci-fix item started, want pending", held, got.Status)
	}

	// The ci-fix item ends: its slot goes to the held task.
	kw.release <- nil
	if got := f.waitStart(t); got != held {
		t.Fatalf("started %s, want %s", got, held)
	}
	f.release[second] <- store.TaskVerified
	f.release[held] <- store.TaskVerified
	waitAll(t, ch)
	if got := kwItem(t, s, id); got.State != store.KeeperWorkDone {
		t.Fatalf("ci-fix item = %s, want done", got.State)
	}
}

func TestCIFixFirstWaitingItemTakesTheFreedSlotBeforeAReadyTask(t *testing.T) {
	t.Parallel()
	ciFixFirst(t, 3, false, true)
}

func TestCIFixFirstQueuedItemTakesTheFreedSlotWithMaxInFlightReached(t *testing.T) {
	t.Parallel()
	ciFixFirst(t, 2, true, false)
}

func TestCIFixFirstQueuedItemTakesTheFreedSlotWithMaxInFlightReachedWithoutLiveLimits(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "k"}, task{id: "a"}, task{id: "b"}, task{id: "c"})
	k := store.TaskID(g, "k")
	ids := []string{store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")}
	ctx := context.Background()
	for _, st := range []string{store.TaskRunning, store.TaskVerified} {
		if err := s.SetTaskStatus(ctx, k, st, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	f := newFake(s, ids...)
	kw := newFakeKeeperWork(s)
	sch := &Scheduler{Store: s, MaxParallel: 2, MaxInFlight: 2, RunTask: f.run, Sleep: pollSleep}
	ch := make(chan runAllResult, 1)
	go func() {
		r, err := sch.Run(ctx, RunOptions{Goal: g, KeeperWork: kw})
		ch <- runAllResult{r, err}
	}()

	first, second := f.waitStart(t), f.waitStart(t)
	i := slices.IndexFunc(ids, func(id string) bool { return id != first && id != second })
	held := ids[i]
	id := kwQueue(t, s, store.KeeperWorkCIFix, k)
	f.release[first] <- store.TaskVerified
	if got := kw.waitStart(t); got.ID != id {
		t.Fatalf("started keeper work %d, want %d", got.ID, id)
	}
	f.noStart(t)
	if got := status(t, s, held); got.Status != store.TaskPending {
		t.Fatalf("%s = %s once the ci-fix item started, want pending", held, got.Status)
	}
	kw.release <- nil
	if got := f.waitStart(t); got != held {
		t.Fatalf("started %s, want %s", got, held)
	}
	f.release[second] <- store.TaskVerified
	f.release[held] <- store.TaskVerified
	waitAll(t, ch)
}
