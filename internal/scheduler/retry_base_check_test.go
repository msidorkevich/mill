package scheduler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// baseCheckBlockOnBase leaves task id blocked the way the gate does when every failing command
// fails on the task's starting point too: an attempt ran, gate-base-failing was recorded, then
// the task was blocked in phase gate.
func baseCheckBlockOnBase(t *testing.T, s *store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	if err := s.SetTaskStatus(ctx, id, store.TaskRunning, store.PhaseGate, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, EventGateBaseFailing, "", id, map[string]any{"attempt": 1, "commands": []string{"make check"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, id, store.TaskBlocked, store.PhaseGate, "gate command(s) fail on the task's starting point too"); err != nil {
		t.Fatal(err)
	}
}

// baseCheckRecorder is a BaseCheck returning reason and err and recording the tasks it saw.
type baseCheckRecorder struct {
	reason string
	err    error

	mu    sync.Mutex
	calls []string
}

func (r *baseCheckRecorder) check(_ context.Context, t store.Task) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, t.ID)
	return r.reason, r.err
}

func (r *baseCheckRecorder) called() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

// baseCheckRun runs the goal with --retry-blocked and the given BaseCheck.
func baseCheckRun(t *testing.T, s *store.Store, g string, f *fake, check func(context.Context, store.Task) (string, error)) (Result, string) {
	t.Helper()
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Sleep: pollSleep, Out: out}
	ch := make(chan runResult, 1)
	go func() {
		r, err := sch.Run(context.Background(), RunOptions{Options: Options{RetryBlocked: true, BaseCheck: check}, Goal: g, PollInterval: time.Millisecond})
		if err != nil {
			ch <- runResult{err: err}
			return
		}
		for _, gr := range r.Goals {
			if gr.GoalID == g {
				ch <- runResult{res: gr}
				return
			}
		}
		ch <- runResult{err: errors.New("no result for the goal")}
	}()
	r := wait(t, ch, out.String)
	if r.err != nil {
		t.Fatalf("run: %v\n%s", r.err, out.String())
	}
	return r.res, out.String()
}

func TestBaseCheckReasonKeepsTaskBlockedWithoutRunningIt(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"})
	a := store.TaskID(g, "a")
	baseCheckBlockOnBase(t, s, a)
	f := newFake(s)
	check := &baseCheckRecorder{reason: "the base still fails `make check`"}

	res, out := baseCheckRun(t, s, g, f, check.check)

	if res.Status != store.GoalBlocked {
		t.Errorf("goal = %+v, want blocked", res)
	}
	if got := check.called(); len(got) != 1 || got[0] != a {
		t.Errorf("BaseCheck calls = %v, want [%s]", got, a)
	}
	if len(f.events) != 0 {
		t.Errorf("RunTask was called: %v", f.events)
	}
	tk := status(t, s, a)
	if tk.Status != store.TaskBlocked || tk.Phase != store.PhaseGate || tk.Reason != check.reason {
		t.Errorf("task = %s/%s/%q, want blocked/gate/%q", tk.Status, tk.Phase, tk.Reason, check.reason)
	}
	if !strings.Contains(out, a+": blocked: "+check.reason) {
		t.Errorf("log does not report the block:\n%s", out)
	}
}

func TestBaseCheckErrorBlocksTaskWithoutRunningIt(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"})
	a := store.TaskID(g, "a")
	baseCheckBlockOnBase(t, s, a)
	f := newFake(s)
	check := &baseCheckRecorder{err: errors.New("git worktree add failed")}

	baseCheckRun(t, s, g, f, check.check)

	if len(f.events) != 0 {
		t.Errorf("RunTask was called: %v", f.events)
	}
	tk := status(t, s, a)
	want := "checking the base before the retry failed: git worktree add failed"
	if tk.Status != store.TaskBlocked || tk.Phase != store.PhaseGate || tk.Reason != want {
		t.Errorf("task = %s/%s/%q, want blocked/gate/%q", tk.Status, tk.Phase, tk.Reason, want)
	}
}

func TestBaseCheckGreenBaseRunsTask(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"})
	a := store.TaskID(g, "a")
	baseCheckBlockOnBase(t, s, a)
	f := newFake(s)
	check := &baseCheckRecorder{}

	res, _ := baseCheckRun(t, s, g, f, check.check)

	if res.Status != store.GoalDone {
		t.Errorf("goal = %+v, want done", res)
	}
	if got := check.called(); len(got) != 1 || got[0] != a {
		t.Errorf("BaseCheck calls = %v, want [%s]", got, a)
	}
	if f.index("start "+a) < 0 {
		t.Errorf("RunTask was not called for %s: %v", a, f.events)
	}
	if tk := status(t, s, a); tk.Status != store.TaskVerified {
		t.Errorf("task = %s, want verified", tk.Status)
	}
}

func TestBaseCheckSkippedForTaskBlockedForAnotherReason(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	// a: plain gate failure. b: failed on its base once, then a later attempt was blocked by
	// something else.
	if err := s.SetTaskStatus(ctx, a, store.TaskBlocked, store.PhaseGate, "gate failed"); err != nil {
		t.Fatal(err)
	}
	baseCheckBlockOnBase(t, s, b)
	if err := s.SetTaskStatus(ctx, b, store.TaskPending, "", ReasonRetry); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, b, store.TaskRunning, store.PhaseImplement, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, b, store.TaskBlocked, store.PhaseImplement, "agent gave up"); err != nil {
		t.Fatal(err)
	}
	f := newFake(s)
	check := &baseCheckRecorder{reason: "the base still fails"}

	res, _ := baseCheckRun(t, s, g, f, check.check)

	if got := check.called(); len(got) != 0 {
		t.Errorf("BaseCheck was called for %v", got)
	}
	if res.Status != store.GoalDone {
		t.Errorf("goal = %+v, want done", res)
	}
	for _, id := range []string{a, b} {
		if f.index("start "+id) < 0 {
			t.Errorf("RunTask was not called for %s: %v", id, f.events)
		}
	}
}

func TestBaseCheckNilRunsTaskBlockedOnBase(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"})
	a := store.TaskID(g, "a")
	baseCheckBlockOnBase(t, s, a)
	f := newFake(s)

	res, _ := baseCheckRun(t, s, g, f, nil)

	if res.Status != store.GoalDone || f.index("start "+a) < 0 {
		t.Errorf("goal = %+v, events %v; want done with %s run", res, f.events, a)
	}
}
