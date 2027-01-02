package scheduler

import (
	"context"
	"slices"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// cffSetup makes a goal of a verified task k and the ready tasks a, b and c.
func cffSetup(t *testing.T) (s *store.Store, g, k string, ids []string) {
	t.Helper()
	s, g = newGoal(t, task{id: "k"}, task{id: "a"}, task{id: "b"}, task{id: "c"})
	k = store.TaskID(g, "k")
	for _, st := range []string{store.TaskRunning, store.TaskVerified} {
		if err := s.SetTaskStatus(context.Background(), k, st, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	return s, g, k, []string{store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")}
}

func TestCIFixFirstWaitingItemTakesTheFreedSlotBeforeAQueuedAttempt(t *testing.T) {
	t.Parallel()
	s, g, k, ids := cffSetup(t)
	f := newFake(s, ids...)
	kw := newFakeCommand(s)
	sch := &Scheduler{Store: s, MaxParallel: 2, MaxInFlight: 4, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunAll(context.Background(), sch, RunOptions{Goal: g, Commands: kw})

	// All three tasks start; the attempt of one is queued when the ci-fix item is.
	first, second := f.waitStartUntil(t, ended), f.waitStartUntil(t, ended)
	held := ids[slices.IndexFunc(ids, func(id string) bool { return id != first && id != second })]
	testenv.EventuallyUntil(t, "the third attempt to be queued", func() bool { return len(aexCommands(t, s, held)) == 1 }, ended)
	id := kwQueue(t, s, store.CommandCIFix, k)
	testenv.EventuallyUntil(t, "the ci-fix item to be claimed", func() bool {
		return kwItem(t, s, id).State == store.CommandRunning
	}, ended)

	f.release[first] <- store.TaskVerified
	if got := kw.swsWaitStart(t, ended); got.ID != id {
		t.Fatalf("started keeper work %d, want %d", got.ID, id)
	}
	f.noStart(t)
	if cmds := aexCommands(t, s, held); len(cmds) != 1 || cmds[0].State != store.CommandQueued {
		t.Fatalf("commands of %s = %+v once the ci-fix item started, want one queued", held, cmds)
	}
	// The ci-fix item ends: its slot goes to the queued attempt.
	kw.release <- nil
	if got := f.waitStartUntil(t, ended); got != held {
		t.Fatalf("started %s, want %s", got, held)
	}
	f.release[second] <- store.TaskVerified
	f.release[held] <- store.TaskVerified
	waitAll(t, ch)
	if got := kwItem(t, s, id); got.State != store.CommandDone {
		t.Fatalf("ci-fix item = %s, want done", got.State)
	}
}

// With max_in_flight reached the item stays queued and the ready task waits naming the CI fix;
// the first slot and room that free go to the item, and the task starts only once it ended.
func TestCIFixFirstQueuedItemTakesTheFreedSlotWithMaxInFlightReached(t *testing.T) {
	t.Parallel()
	for _, live := range []bool{true, false} {
		name := "fixed limits"
		if live {
			name = "live limits"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, g, k, ids := cffSetup(t)
			f := newFake(s, ids...)
			kw := newFakeCommand(s)
			sch := &Scheduler{Store: s, MaxParallel: 2, MaxInFlight: 2, RunTask: f.run, Sleep: pollSleep}
			if live {
				// Live limits make the run poll while max_in_flight is reached, so the held task's
				// wait reason follows the queue before a slot frees.
				sch.Limits = func() (int, int, int) { return 2, 2, 0 }
			}
			ch, ended := swsRunAll(context.Background(), sch, RunOptions{Goal: g, Commands: kw})

			first, second := f.waitStartUntil(t, ended), f.waitStartUntil(t, ended)
			held := ids[slices.IndexFunc(ids, func(id string) bool { return id != first && id != second })]
			id := kwQueue(t, s, store.CommandCIFix, k)
			if live {
				swrAwait(t, s, held, "waiting: CI fix of "+k+" takes the next agent slot", ended)
			}
			if got := kwItem(t, s, id); got.State != store.CommandQueued {
				t.Fatalf("ci-fix item = %s while max_in_flight is reached, want queued", got.State)
			}

			f.release[first] <- store.TaskVerified
			if got := kw.swsWaitStart(t, ended); got.ID != id {
				t.Fatalf("started keeper work %d, want %d", got.ID, id)
			}
			f.noStart(t)
			if got := status(t, s, held); got.Status != store.TaskPending {
				t.Fatalf("%s = %s once the ci-fix item started, want pending", held, got.Status)
			}
			kw.release <- nil
			if got := f.waitStartUntil(t, ended); got != held {
				t.Fatalf("started %s, want %s", got, held)
			}
			f.release[second] <- store.TaskVerified
			f.release[held] <- store.TaskVerified
			waitAll(t, ch)
			if got := kwItem(t, s, id); got.State != store.CommandDone {
				t.Fatalf("ci-fix item = %s, want done", got.State)
			}
		})
	}
}
