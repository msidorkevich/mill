package scheduler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
)

// lhHold is an injected LoadHold: it reports held (or err) until changed, and counts calls.
type lhHold struct {
	mu    sync.Mutex
	held  bool
	err   error
	calls int
	// first, when set, answers the first call instead.
	first *bool
}

func (h *lhHold) check(context.Context) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	if h.first != nil {
		held := *h.first
		h.first = nil
		return held, nil
	}
	return h.held, h.err
}

func (h *lhHold) set(held bool, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.held, h.err = held, err
}

func (h *lhHold) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

// lhAwaitCalls polls until LoadHold was asked at least n more times than at the call.
func (h *lhHold) lhAwaitCalls(t *testing.T, n int) {
	t.Helper()
	target := h.count() + n
	deadline := time.Now().Add(hangGuard)
	for h.count() < target {
		if time.Now().After(deadline) {
			t.Fatalf("LoadHold asked %d times, want %d", h.count(), target)
		}
		time.Sleep(time.Millisecond)
	}
}

func lhNoStart(t *testing.T, f *fake) {
	t.Helper()
	select {
	case id := <-f.started:
		t.Fatalf("task %s started while a gate waits for load", id)
	default:
	}
}

func TestLoadHoldStartsNoTaskUntilItEnds(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	f := newFake(s)
	h := &lhHold{held: true}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Out: out, Sleep: pollSleep, LoadHold: h.check}
	ch := runAsync(context.Background(), sch, g, Options{})
	// Several polls see the hold; none starts a task.
	h.lhAwaitCalls(t, 5)
	lhNoStart(t, f)
	h.set(false, nil)
	r := wait(t, ch, out.String)
	if r.err != nil || r.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", r.res, r.err, out)
	}
	log := out.String()
	if n := strings.Count(log, loadHoldBegins+"\n"); n != 1 {
		t.Errorf("hold begins %d times in the log, want 1:\n%s", n, log)
	}
	if n := strings.Count(log, loadHoldEnds+"\n"); n != 1 {
		t.Errorf("hold ends %d times in the log, want 1:\n%s", n, log)
	}
	if strings.Index(log, loadHoldEnds) > strings.Index(log, "started") {
		t.Errorf("a task started before the hold ended:\n%s", log)
	}
}

func TestLoadHoldLetsRunningTaskFinishAndHoldsTheNext(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s, a)
	notHeld := false
	h := &lhHold{first: &notHeld}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Out: out, Sleep: pollSleep, LoadHold: h.check}
	ch := runAsync(context.Background(), sch, g, Options{})
	if id := f.waitStart(t); id != a {
		t.Fatalf("started %s, want %s", id, a)
	}
	// A gate begins to wait for load while a runs: a still runs to its end.
	h.set(true, nil)
	f.release[a] <- store.TaskVerified
	deadline := time.Now().Add(hangGuard)
	for {
		tk, err := s.GetTask(context.Background(), a)
		if err != nil {
			t.Fatal(err)
		}
		if tk.Status == store.TaskVerified {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not finish while held: %s", a, taskStates(s, a, b))
		}
		time.Sleep(time.Millisecond)
	}
	// b is ready now but held.
	h.lhAwaitCalls(t, 5)
	lhNoStart(t, f)
	h.set(false, nil)
	if id := f.waitStart(t); id != b {
		t.Fatalf("started %s, want %s", id, b)
	}
	r := wait(t, ch, out.String)
	if r.err != nil || r.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", r.res, r.err, out)
	}
}

func TestLoadHoldErrorHoldsStartsAndIsPrinted(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"})
	f := newFake(s)
	h := &lhHold{err: errors.New("read the claims: database is locked")}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Out: out, Sleep: pollSleep, LoadHold: h.check}
	ch := runAsync(context.Background(), sch, g, Options{})
	h.lhAwaitCalls(t, 5)
	lhNoStart(t, f)
	h.set(false, nil)
	r := wait(t, ch, out.String)
	if r.err != nil || r.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", r.res, r.err, out)
	}
	log := out.String()
	if n := strings.Count(log, "database is locked"); n != 1 {
		t.Errorf("the LoadHold error is printed %d times, want 1:\n%s", n, log)
	}
	if !strings.Contains(log, loadHoldBegins) || strings.Index(log, loadHoldEnds) > strings.Index(log, "started") {
		t.Errorf("want the hold to begin on the error and end before the start:\n%s", log)
	}
}

func TestLoadHoldDelaysNextAgentPhaseOfRunningTask(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"})
	h := &lhHold{}
	acquired := make(chan error, 1)
	run := func(ctx context.Context, id string) (pipeline.Outcome, error) {
		if err := s.SetTaskStatus(context.WithoutCancel(ctx), id, store.TaskRunning, store.PhaseImplement, ""); err != nil {
			return pipeline.Outcome{}, err
		}
		slot := pipeline.AgentSlotFrom(ctx)
		// The task enters its gate, which waits for load, and then needs its next agent.
		slot.Release()
		h.set(true, nil)
		acquired <- slot.Acquire(ctx)
		if err := s.SetTaskStatus(context.WithoutCancel(ctx), id, store.TaskVerified, "", ""); err != nil {
			return pipeline.Outcome{}, err
		}
		return pipeline.Outcome{Status: store.TaskVerified}, nil
	}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: run, Out: out, Sleep: pollSleep, LoadHold: h.check}
	// A running task waits for the hold on its own at the poll interval, not through Sleep.
	ch := make(chan runResult, 1)
	go func() {
		rr, err := sch.Run(context.Background(), RunOptions{Goal: g, PollInterval: time.Millisecond})
		var res Result
		if len(rr.Goals) == 1 {
			res = rr.Goals[0]
		}
		ch <- runResult{res, err}
	}()
	h.lhAwaitCalls(t, 5)
	select {
	case err := <-acquired:
		t.Fatalf("the next agent phase took a slot while a gate waits for load (err %v)", err)
	default:
	}
	h.set(false, nil)
	select {
	case err := <-acquired:
		if err != nil {
			t.Fatalf("Acquire = %v", err)
		}
	case <-time.After(hangGuard):
		t.Fatal("the next agent phase did not start after the hold ended")
	}
	r := wait(t, ch, out.String)
	if r.err != nil || r.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", r.res, r.err, out)
	}
}
