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
	"github.com/msidorkevich/mill/internal/testenv"
)

// waitingForHost is the wait reason shown for a task while the run is held.
const waitingForHost = "waiting for the host to work"

const hostReason = "host: herdr pane closed"

// hostFake wraps the fake runner: the next runs of a task listed in fail end with a host
// failure (blocked, the attempt not counted), the others run as the fake decides. runs counts
// runs.
type hostFake struct {
	*fake
	mu   sync.Mutex
	fail map[string]int
	runs map[string]int
}

func newHostFake(s *store.Store, hold ...string) *hostFake {
	return &hostFake{fake: newFake(s, hold...), fail: map[string]int{}, runs: map[string]int{}}
}

func (h *hostFake) run(ctx context.Context, id string) (pipeline.Outcome, error) {
	h.mu.Lock()
	h.runs[id]++
	n := h.fail[id]
	if n > 0 {
		h.fail[id] = n - 1
	}
	h.mu.Unlock()
	if n == 0 {
		return h.fake.run(ctx, id)
	}
	bg := context.WithoutCancel(ctx)
	if err := h.s.SetTaskStatus(bg, id, store.TaskRunning, store.PhaseImplement, ""); err != nil {
		return pipeline.Outcome{}, err
	}
	h.started <- id
	if err := h.s.SetTaskStatus(bg, id, store.TaskBlocked, store.PhaseImplement, hostReason); err != nil {
		return pipeline.Outcome{}, err
	}
	return pipeline.Outcome{Status: store.TaskBlocked, Reason: hostReason, HostFailed: true}, nil
}

func (h *hostFake) runsOf(id string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.runs[id]
}

func TestHostHoldCheckPassingRetriesTaskAtOnceWithoutHold(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	h := newHostFake(s)
	h.fail[a] = 1
	calls := 0
	check := func(ctx context.Context) error {
		calls++
		if hold, ok := runHold(t, s, root); ok {
			t.Errorf("HostCheck call %d: run hold = %+v, want none", calls, hold)
		}
		return nil
	}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: h.run, Out: out, Sleep: pollSleep}
	r := waitUnreachRun(t, runAllAsync(ctx, sch, RunOptions{Goal: g, PollInterval: time.Millisecond,
		Options: Options{RepoDir: root, HostCheck: check}}), out)
	if r.err != nil || len(r.res.Goals) != 1 || r.res.Goals[0].Status != store.GoalDone {
		t.Fatalf("Run = %+v, %v\n%s", r.res, r.err, out)
	}
	if calls != 1 {
		t.Errorf("HostCheck called %d times, want once", calls)
	}
	if n := h.runsOf(a); n != 2 {
		t.Errorf("a ran %d times, want 2 (again right after the host failure)", n)
	}
	for _, id := range []string{a, b} {
		if got := status(t, s, id); got.Status != store.TaskVerified {
			t.Errorf("%s = %s, want verified", id, got.Status)
		}
	}
	if hold, ok := runHold(t, s, root); ok {
		t.Errorf("run hold after the run = %+v, want none", hold)
	}
	log := out.String()
	if strings.Contains(log, "host does not work") {
		t.Errorf("log has a host hold with a passing HostCheck:\n%s", log)
	}
	if !strings.Contains(log, a+": back to pending ("+ReasonHostWorks+")\n") {
		t.Errorf("log does not say a went back to pending:\n%s", log)
	}
}

func TestHostHoldCheckFailingHoldsStartsUntilItPasses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	s, g, _, _ := kwGoal(t, store.CommandCIFix, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	h := newHostFake(s)
	h.fail[a] = 1
	kw := newFakeCommand(s)
	kw.release <- nil
	kw.release <- nil
	out := &syncBuf{}
	var item int64
	calls := 0
	const fails = 4
	check := func(ctx context.Context) error {
		calls++
		if calls == 1 {
			// The check right after the failure: no hold yet.
			return errors.New("herdr: server not running")
		}
		hold, ok := runHold(t, s, root)
		if !ok || hold.Kind != store.RunHoldHost || hold.What != "herdr: server not running" || hold.PID == 0 {
			t.Errorf("HostCheck call %d: run hold = %+v, %v; want a host hold", calls, hold, ok)
		}
		if got := status(t, s, b); got.Status != store.TaskPending || got.WaitReason != waitingForHost {
			t.Errorf("HostCheck call %d: b = %s, wait reason %q; want pending waiting %q", calls, got.Status, got.WaitReason, waitingForHost)
		}
		if got := status(t, s, a); got.Status != store.TaskBlocked || got.Reason != hostReason {
			t.Errorf("HostCheck call %d: a = %s %q; want blocked by the host", calls, got.Status, got.Reason)
		}
		if n := h.runsOf(b); n != 0 {
			t.Errorf("HostCheck call %d: b ran %d times while held", calls, n)
		}
		if calls == 2 {
			item = kwQueue(t, s, store.CommandCIFix, store.TaskID(g, "k"))
		} else if got := kwItem(t, s, item); got.State != store.CommandQueued {
			t.Errorf("HostCheck call %d: keeper work = %s while held, want queued", calls, got.State)
		}
		if calls <= fails {
			return errors.New("herdr: server not running")
		}
		return nil
	}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: h.run, Out: out, Sleep: pollSleep}
	r := waitUnreachRun(t, runAllAsync(ctx, sch, RunOptions{Goal: g, Commands: kw, PollInterval: time.Millisecond,
		Options: Options{RepoDir: root, HostCheck: check}}), out)
	if r.err != nil || len(r.res.Goals) != 1 || r.res.Goals[0].Status != store.GoalDone {
		t.Fatalf("Run = %+v, %v\n%s", r.res, r.err, out)
	}
	if calls != fails+1 {
		t.Fatalf("HostCheck called %d times, want %d\n%s", calls, fails+1, out)
	}
	if n := h.runsOf(a); n != 2 {
		t.Fatalf("a ran %d times, want 2 (again after the hold)", n)
	}
	for _, id := range []string{a, b} {
		if got := status(t, s, id); got.Status != store.TaskVerified || got.WaitReason != "" {
			t.Errorf("%s = %s, wait reason %q; want verified without one", id, got.Status, got.WaitReason)
		}
	}
	if got := kwItem(t, s, item); got.State != store.CommandDone {
		t.Errorf("keeper work queued during the hold = %s, want done after it", got.State)
	}
	if hold, ok := runHold(t, s, root); ok {
		t.Errorf("run hold after resume = %+v, want none", hold)
	}
	log := out.String()
	for _, want := range []string{
		"host does not work: herdr: server not running; starting no tasks until it works again\n",
		"host works again; resuming\n",
	} {
		if strings.Count(log, want) != 1 {
			t.Errorf("log has %q %d times, want once:\n%s", want, strings.Count(log, want), log)
		}
	}
}

func TestHostHoldResumesOnlyTasksStillBlockedByTheHost(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	s, g := newGoal(t, task{id: "a"})
	a := store.TaskID(g, "a")
	h := newHostFake(s)
	h.fail[a] = 1
	const other = "blocked by hand"
	calls := 0
	check := func(ctx context.Context) error {
		calls++
		if calls == 2 {
			if err := s.SetTaskStatus(context.Background(), a, store.TaskBlocked, store.PhaseImplement, other); err != nil {
				t.Error(err)
			}
		}
		if calls < 3 {
			return errors.New("offline")
		}
		return nil
	}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: h.run, Out: out, Sleep: pollSleep}
	r := waitUnreachRun(t, runAllAsync(ctx, sch, RunOptions{Goal: g, PollInterval: time.Millisecond,
		Options: Options{RepoDir: root, HostCheck: check}}), out)
	if r.err != nil || len(r.res.Goals) != 1 || r.res.Goals[0].Status != store.GoalBlocked {
		t.Fatalf("Run = %+v, %v; want the goal blocked\n%s", r.res, r.err, out)
	}
	if got := status(t, s, a); got.Status != store.TaskBlocked || got.Reason != other {
		t.Errorf("a = %s %q; want still blocked with %q", got.Status, got.Reason, other)
	}
	if n := h.runsOf(a); n != 1 {
		t.Errorf("a ran %d times, want once", n)
	}
	if hold, ok := runHold(t, s, root); ok {
		t.Errorf("run hold after the run = %+v, want none", hold)
	}
}

func TestHostHoldIsClearedWhenTheRunEndsWhileHeld(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	h := newHostFake(s)
	h.fail[a] = 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	check := func(cctx context.Context) error {
		calls++
		if calls > 1 {
			if _, ok := runHold(t, s, root); !ok {
				t.Errorf("HostCheck call %d: no run hold", calls)
			}
		}
		if calls == 3 {
			cancel()
		}
		return errors.New("offline")
	}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: h.run, Out: out, Sleep: pollSleep}
	r := waitUnreachRun(t, runAllAsync(ctx, sch, RunOptions{Goal: g, PollInterval: time.Millisecond,
		Options: Options{RepoDir: root, HostCheck: check}}), out)
	if r.err != nil || len(r.res.Goals) != 1 || r.res.Goals[0].Reason != InterruptedReason(g) {
		t.Fatalf("Run = %+v, %v; want the goal interrupted\n%s", r.res, r.err, out)
	}
	if hold, ok := runHold(t, s, root); ok {
		t.Fatalf("run hold after the run ended = %+v, want none", hold)
	}
	if got := status(t, s, b); got.WaitReason != "" || h.runsOf(b) != 0 {
		t.Fatalf("b = %s, wait reason %q, ran %d times; want no wait reason and no run", got.Status, got.WaitReason, h.runsOf(b))
	}
}

func TestHostHoldRunningTaskFinishesWhileHeld(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c"})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	h := newHostFake(s, b)
	h.fail[a] = 1
	works := make(chan struct{})
	check := func(ctx context.Context) error {
		select {
		case <-works:
			return nil
		default:
			return errors.New("offline")
		}
	}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: h.run, Out: out, Sleep: pollSleep}
	ch, ended := swsRunAllAsync(ctx, sch, RunOptions{Goal: g, PollInterval: time.Millisecond, Options: Options{RepoDir: root, HostCheck: check}})
	testenv.EventuallyUntil(t, "the hold to begin and c to wait for it", func() bool {
		hold, ok := runHold(t, s, root)
		return ok && hold.Kind == store.RunHoldHost && status(t, s, c).WaitReason == waitingForHost
	}, ended)
	if n := h.runsOf(c); n != 0 {
		t.Fatalf("c ran %d times while held", n)
	}
	h.release[b] <- store.TaskVerified
	testenv.EventuallyUntil(t, "b to finish while held", func() bool { return status(t, s, b).Status == store.TaskVerified }, ended)
	if _, ok := runHold(t, s, root); !ok {
		t.Fatalf("the hold ended before HostCheck passed\n%s", out)
	}
	close(works)
	r := waitUnreachRun(t, ch, out)
	if r.err != nil || len(r.res.Goals) != 1 || r.res.Goals[0].Status != store.GoalDone {
		t.Fatalf("Run = %+v, %v\n%s", r.res, r.err, out)
	}
	for _, id := range []string{a, b, c} {
		if got := status(t, s, id); got.Status != store.TaskVerified {
			t.Errorf("%s = %s, want verified", id, got.Status)
		}
	}
}

func TestHostHoldWithoutHostCheckLeavesTaskBlocked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	s, g := newGoal(t, task{id: "a"})
	a := store.TaskID(g, "a")
	h := newHostFake(s)
	h.fail[a] = 1
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: h.run, Out: out, Sleep: pollSleep}
	r := waitUnreachRun(t, runAllAsync(ctx, sch, RunOptions{Goal: g, PollInterval: time.Millisecond, Options: Options{RepoDir: root}}), out)
	if r.err != nil || len(r.res.Goals) != 1 || r.res.Goals[0].Status != store.GoalBlocked {
		t.Fatalf("Run = %+v, %v; want the goal blocked\n%s", r.res, r.err, out)
	}
	if got := status(t, s, a); got.Status != store.TaskBlocked || got.Reason != hostReason || h.runsOf(a) != 1 {
		t.Fatalf("a = %s %q, ran %d times; want blocked by the host after one run", got.Status, got.Reason, h.runsOf(a))
	}
	if hold, ok := runHold(t, s, root); ok {
		t.Fatalf("run hold without HostCheck = %+v, want none", hold)
	}
}
