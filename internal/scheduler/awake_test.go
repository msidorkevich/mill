package scheduler

import (
	"context"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// countingAwake is an Awake that counts its holders and every Acquire and Release.
type countingAwake struct {
	mu                 sync.Mutex
	held               int
	acquires, releases int
}

func (a *countingAwake) Acquire() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.held++
	a.acquires++
}

func (a *countingAwake) Release() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.held--
	a.releases++
	return nil
}

// counts returns the holders now, and the Acquire and Release calls so far.
func (a *countingAwake) counts() (held, acquires, releases int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.held, a.acquires, a.releases
}

func TestAwakeHeldWhileTasksRunAndReleasedWhenTheyEnd(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s, a, b)
	aw := &countingAwake{}
	// Each task run, its agent attempts and gates, sees the assertion held from its start.
	heldAtStart := make(chan int, 2)
	run := func(ctx context.Context, id string) (pipeline.Outcome, error) {
		h, _, _ := aw.counts()
		heldAtStart <- h
		return f.run(ctx, id)
	}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: run, Sleep: pollSleep}
	ch := runAsync(context.Background(), sch, g, Options{Awake: aw})

	f.waitStart(t)
	f.waitStart(t)
	for range 2 {
		if h := testenv.Receive(t, "a task run to start", heldAtStart); h < 1 {
			t.Fatalf("assertion holders at a task's start = %d, want at least 1", h)
		}
	}
	if h, _, _ := aw.counts(); h != 2 {
		t.Fatalf("assertion holders with two tasks running = %d, want 2", h)
	}
	f.release[a] <- store.TaskVerified
	testenv.Eventually(t, "the ended task to release the assertion", func() bool {
		h, _, _ := aw.counts()
		return h == 1
	})
	f.release[b] <- store.TaskVerified
	r := wait(t, ch)
	if r.err != nil || r.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v", r)
	}
	if h, acq, rel := aw.counts(); h != 0 || acq != 2 || rel != 2 {
		t.Fatalf("after the run: holders %d, acquires %d, releases %d; want 0, 2, 2", h, acq, rel)
	}
}

func TestAwakeHeldWhileKeeperWorkRunsAndReleasedWhenItEnds(t *testing.T) {
	t.Parallel()
	s, g, _, id := kwGoal(t, store.KeeperWorkGate)
	kw := newFakeKeeperWork(s)
	aw := &countingAwake{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: newFake(s).run, Sleep: pollSleep}
	ch := make(chan runAllResult, 1)
	go func() {
		r, err := sch.Run(context.Background(), RunOptions{Options: Options{Awake: aw}, Goal: g, KeeperWork: kw})
		ch <- runAllResult{r, err}
	}()

	kw.waitStart(t)
	if h, _, _ := aw.counts(); h != 1 {
		t.Fatalf("assertion holders while keeper work runs = %d, want 1", h)
	}
	kw.release <- nil
	waitAll(t, ch)
	if got := kwItem(t, s, id); got.State != store.KeeperWorkDone {
		t.Fatalf("keeper work = %s, want done", got.State)
	}
	if h, acq, rel := aw.counts(); h != 0 || acq != 1 || rel != 1 {
		t.Fatalf("after the run: holders %d, acquires %d, releases %d; want 0, 1, 1", h, acq, rel)
	}
}

func TestAwakeNotHeldWithNothingInFlight(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"})
	a := store.TaskID(g, "a")
	for _, st := range []string{store.TaskRunning, store.TaskVerified} {
		if err := s.SetTaskStatus(context.Background(), a, st, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	aw := &countingAwake{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: newFake(s).run, Sleep: pollSleep}
	r := wait(t, runAsync(context.Background(), sch, g, Options{Awake: aw}))
	if r.err != nil {
		t.Fatalf("RunGoal: %v", r.err)
	}
	if h, acq, _ := aw.counts(); h != 0 || acq != 0 {
		t.Fatalf("with nothing to run: holders %d, acquires %d; want 0, 0", h, acq)
	}
}
