package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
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

// lhAwaitCalls polls until LoadHold was asked at least n more times than at the call,
// failing at once when end, the run asking it, has ended first.
func (h *lhHold) lhAwaitCalls(t *testing.T, n int, end testenv.End) {
	t.Helper()
	target := h.count() + n
	testenv.EventuallyUntil(t, fmt.Sprintf("LoadHold to be asked %d times", target), func() bool {
		return h.count() >= target
	}, end)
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
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})
	// Several polls see the hold; none starts a task.
	h.lhAwaitCalls(t, 5, ended)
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
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})
	if id := f.waitStartUntil(t, ended); id != a {
		t.Fatalf("started %s, want %s", id, a)
	}
	// A gate begins to wait for load while a runs: a still runs to its end.
	h.set(true, nil)
	f.release[a] <- store.TaskVerified
	testenv.EventuallyUntil(t, a+" to finish while held", func() bool {
		tk, err := s.GetTask(context.Background(), a)
		if err != nil {
			t.Fatal(err)
		}
		return tk.Status == store.TaskVerified
	}, ended)
	// b is ready now but held.
	h.lhAwaitCalls(t, 5, ended)
	lhNoStart(t, f)
	h.set(false, nil)
	if id := f.waitStartUntil(t, ended); id != b {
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
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})
	h.lhAwaitCalls(t, 5, ended)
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
	started := make(chan struct{})
	run := func(ctx context.Context, id string) (pipeline.Outcome, error) {
		bg := context.WithoutCancel(ctx)
		if err := s.SetTaskStatus(bg, id, store.TaskRunning, store.PhaseImplement, ""); err != nil {
			return pipeline.Outcome{}, err
		}
		// The task enters its gate, which waits for load, and then needs its next agent.
		h.set(true, nil)
		if _, err := agentPart(ctx, s, id, func(context.Context) error {
			close(started)
			return nil
		}); err != nil {
			return pipeline.Outcome{}, err
		}
		return pipeline.Outcome{Status: store.TaskVerified}, s.SetTaskStatus(bg, id, store.TaskVerified, "", "")
	}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: run, Out: out, Sleep: pollSleep, LoadHold: h.check}
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})
	h.lhAwaitCalls(t, 5, ended)
	select {
	case <-started:
		t.Fatal("the next agent started while a gate waits for load")
	default:
	}
	if cmds := aexCommands(t, s, store.TaskID(g, "a")); len(cmds) != 1 || cmds[0].State != store.CommandQueued || cmds[0].Waiting != agentLoadHoldNote {
		t.Fatalf("commands = %+v, want one queued that waits for load", cmds)
	}
	h.set(false, nil)
	testenv.ReceiveUntil(t, "the next agent to start after the hold ended", started, ended)
	r := wait(t, ch, out.String)
	if r.err != nil || r.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", r.res, r.err, out)
	}
}
