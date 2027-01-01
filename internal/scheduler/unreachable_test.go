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

// waitingForReachable is the wait reason shown for a task while the run is held.
const waitingForReachable = "waiting for the API and origin to be reachable"

const unreachReason = "unreachable: getaddrinfo ENOTFOUND api.anthropic.com; mill resumes once the API and origin can be reached"

// unreachFake wraps the fake runner: the next runs of a task listed in unreach end unreachable
// (blocked, the attempt not counted), the others run as the fake decides. runs counts runs.
type unreachFake struct {
	*fake
	mu      sync.Mutex
	unreach map[string]int
	runs    map[string]int
}

func newUnreachFake(s *store.Store, hold ...string) *unreachFake {
	return &unreachFake{fake: newFake(s, hold...), unreach: map[string]int{}, runs: map[string]int{}}
}

func (u *unreachFake) run(ctx context.Context, id string) (pipeline.Outcome, error) {
	u.mu.Lock()
	u.runs[id]++
	n := u.unreach[id]
	if n > 0 {
		u.unreach[id] = n - 1
	}
	u.mu.Unlock()
	if n == 0 {
		return u.fake.run(ctx, id)
	}
	bg := context.WithoutCancel(ctx)
	if err := u.s.SetTaskStatus(bg, id, store.TaskRunning, store.PhaseImplement, ""); err != nil {
		return pipeline.Outcome{}, err
	}
	u.started <- id
	if err := u.s.SetTaskStatus(bg, id, store.TaskBlocked, store.PhaseImplement, unreachReason); err != nil {
		return pipeline.Outcome{}, err
	}
	return pipeline.Outcome{Status: store.TaskBlocked, Reason: unreachReason, Unreachable: true}, nil
}

func (u *unreachFake) runsOf(id string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.runs[id]
}

func runHold(t *testing.T, s *store.Store, root string) (store.RunHold, bool) {
	t.Helper()
	h, ok, err := s.RunHold(context.Background(), root)
	if err != nil {
		t.Error(err)
	}
	return h, ok
}

type runAllAsyncResult struct {
	res RunResult
	err error
}

func runAllAsync(ctx context.Context, sch *Scheduler, o RunOptions) chan runAllAsyncResult {
	ch, _ := swsRunAllAsync(ctx, sch, o)
	return ch
}

// swsRunAllAsync is runAllAsync that also returns the End of the goroutine running Run: it
// closes once Run has returned and its result is on the channel.
func swsRunAllAsync(ctx context.Context, sch *Scheduler, o RunOptions) (chan runAllAsyncResult, testenv.End) {
	ch := make(chan runAllAsyncResult, 1)
	end := swsGo("Scheduler.Run returned", func() {
		r, err := sch.Run(ctx, o)
		ch <- runAllAsyncResult{r, err}
	})
	return ch, end
}

func waitUnreachRun(t *testing.T, ch chan runAllAsyncResult, out *syncBuf) runAllAsyncResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-testenv.HangContext(t).Done():
		t.Fatalf("timed out waiting for Run\n%s", out)
		return runAllAsyncResult{}
	}
}

func TestUnreachableHoldsStartsUntilReachThenRunsTaskAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	s, g, _, _ := kwGoal(t, store.CommandCIFix, task{id: "a"}, task{id: "b"})
	// The queued item would start in the first poll: it is done first, so the item that
	// matters is the one queued during the hold.
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	u := newUnreachFake(s)
	u.unreach[a] = 1
	kw := newFakeCommand(s)
	kw.release <- nil
	kw.release <- nil
	out := &syncBuf{}
	var item int64
	calls, resumes := 0, 0
	const fails = 4
	reach := func(ctx context.Context) error {
		calls++
		h, ok := runHold(t, s, root)
		if !ok || h.Kind != store.RunHoldUnreachable || h.What != unreachReason || h.PID == 0 {
			t.Errorf("Reach call %d: run hold = %+v, %v; want an unreachable hold", calls, h, ok)
		}
		if got := status(t, s, b); got.Status != store.TaskPending || got.WaitReason != waitingForReachable {
			t.Errorf("Reach call %d: b = %s, wait reason %q; want pending waiting %q", calls, got.Status, got.WaitReason, waitingForReachable)
		}
		if n := u.runsOf(b); n != 0 {
			t.Errorf("Reach call %d: b ran %d times while held", calls, n)
		}
		if calls == 1 {
			item = kwQueue(t, s, store.CommandCIFix, store.TaskID(g, "k"))
		} else if got := kwItem(t, s, item); got.State != store.CommandQueued {
			t.Errorf("Reach call %d: keeper work = %s while held, want queued", calls, got.State)
		}
		if calls <= fails {
			return errors.New("dial tcp: no route to host")
		}
		return nil
	}
	onReachable := func(ctx context.Context) error { resumes++; return nil }
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: u.run, Out: out, Sleep: pollSleep}
	r := waitUnreachRun(t, runAllAsync(ctx, sch, RunOptions{Goal: g, Commands: kw, PollInterval: time.Millisecond,
		Options: Options{RepoDir: root, Reach: reach, OnReachable: onReachable}}), out)
	if r.err != nil || len(r.res.Goals) != 1 || r.res.Goals[0].Status != store.GoalDone {
		t.Fatalf("Run = %+v, %v\n%s", r.res, r.err, out)
	}
	if calls != fails+1 || resumes != 1 {
		t.Fatalf("Reach called %d times, OnReachable %d times; want %d and 1\n%s", calls, resumes, fails+1, out)
	}
	if n := u.runsOf(a); n != 2 {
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
	if h, ok := runHold(t, s, root); ok {
		t.Errorf("run hold after resume = %+v, want none", h)
	}
	log := out.String()
	for _, want := range []string{
		"API or origin unreachable: " + unreachReason + "; starting no agents, keeper work or publishes until it can be reached\n",
		"API and origin reachable again; resuming\n",
	} {
		if strings.Count(log, want) != 1 {
			t.Errorf("log has %q %d times, want once:\n%s", want, strings.Count(log, want), log)
		}
	}
}

func TestUnreachableHoldLetsRunningTaskFinish(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c"})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	u := newUnreachFake(s, b)
	u.unreach[a] = 1
	reachable := make(chan struct{})
	reach := func(ctx context.Context) error {
		select {
		case <-reachable:
			return nil
		default:
			return errors.New("offline")
		}
	}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: u.run, Out: out, Sleep: pollSleep}
	ch, ended := swsRunAllAsync(ctx, sch, RunOptions{Goal: g, PollInterval: time.Millisecond, Options: Options{RepoDir: root, Reach: reach}})
	testenv.EventuallyUntil(t, "the hold to begin and c to wait for it", func() bool {
		_, ok := runHold(t, s, root)
		return ok && status(t, s, c).WaitReason == waitingForReachable
	}, ended)
	if n := u.runsOf(c); n != 0 {
		t.Fatalf("c ran %d times while held", n)
	}
	u.release[b] <- store.TaskVerified
	testenv.EventuallyUntil(t, "b to finish while held", func() bool { return status(t, s, b).Status == store.TaskVerified }, ended)
	if _, ok := runHold(t, s, root); !ok {
		t.Fatalf("the hold ended before Reach returned nil\n%s", out)
	}
	close(reachable)
	r := waitUnreachRun(t, ch, out)
	if r.err != nil || len(r.res.Goals) != 1 || r.res.Goals[0].Status != store.GoalDone {
		t.Fatalf("Run = %+v, %v\n%s", r.res, r.err, out)
	}
	if n := u.runsOf(b); n != 1 {
		t.Fatalf("b ran %d times, want once", n)
	}
	for _, id := range []string{a, b, c} {
		if got := status(t, s, id); got.Status != store.TaskVerified {
			t.Errorf("%s = %s, want verified", id, got.Status)
		}
	}
}

func TestUnreachableCallsOnReachableOncePerResume(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	s, g := newGoal(t, task{id: "a"})
	a := store.TaskID(g, "a")
	u := newUnreachFake(s)
	u.unreach[a] = 2
	calls, resumes := 0, 0
	reach := func(ctx context.Context) error {
		calls++
		if calls%3 != 0 {
			return errors.New("offline")
		}
		return nil
	}
	onReachable := func(ctx context.Context) error {
		resumes++
		if _, ok := runHold(t, s, root); ok {
			t.Errorf("OnReachable %d: the run hold is still set", resumes)
		}
		return nil
	}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: u.run, Out: out, Sleep: pollSleep}
	r := waitUnreachRun(t, runAllAsync(ctx, sch, RunOptions{Goal: g, PollInterval: time.Millisecond,
		Options: Options{RepoDir: root, Reach: reach, OnReachable: onReachable, WaitOnLimit: true}}), out)
	if r.err != nil || len(r.res.Goals) != 1 || r.res.Goals[0].Status != store.GoalDone {
		t.Fatalf("Run = %+v, %v\n%s", r.res, r.err, out)
	}
	if resumes != 2 || calls != 6 || u.runsOf(a) != 3 {
		t.Fatalf("OnReachable %d times, Reach %d times, a ran %d times; want 2, 6, 3\n%s", resumes, calls, u.runsOf(a), out)
	}
}

func TestUnreachableHoldIsClearedWhenTheRunIsCancelled(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	u := newUnreachFake(s)
	u.unreach[a] = 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	reach := func(rctx context.Context) error {
		calls++
		if _, ok := runHold(t, s, root); !ok {
			t.Errorf("Reach call %d: no run hold", calls)
		}
		if calls == 3 {
			cancel()
		}
		return errors.New("offline")
	}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: u.run, Out: out, Sleep: pollSleep}
	r := waitUnreachRun(t, runAllAsync(ctx, sch, RunOptions{Goal: g, PollInterval: time.Millisecond, Options: Options{RepoDir: root, Reach: reach}}), out)
	if r.err != nil || len(r.res.Goals) != 1 || r.res.Goals[0].Reason != InterruptedReason(g) {
		t.Fatalf("Run = %+v, %v; want the goal interrupted\n%s", r.res, r.err, out)
	}
	if h, ok := runHold(t, s, root); ok {
		t.Fatalf("run hold after cancel = %+v, want none", h)
	}
	if got := status(t, s, b); got.WaitReason != "" || u.runsOf(b) != 0 {
		t.Fatalf("b = %s, wait reason %q, ran %d times; want no wait reason and no run", got.Status, got.WaitReason, u.runsOf(b))
	}
}

func TestUnreachableWithoutReachEndsRunLikeAUsageLimit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	u := newUnreachFake(s)
	u.unreach[a] = 1
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: u.run, Out: out, Sleep: pollSleep}
	r := waitUnreachRun(t, runAllAsync(ctx, sch, RunOptions{Goal: g, PollInterval: time.Millisecond, Options: Options{RepoDir: root}}), out)
	if r.err != nil || len(r.res.Goals) != 1 || r.res.Goals[0].Status != store.GoalBlocked {
		t.Fatalf("Run = %+v, %v; want the goal blocked\n%s", r.res, r.err, out)
	}
	if n := u.runsOf(b); n != 0 {
		t.Fatalf("b ran %d times after the unreachable outcome", n)
	}
	if got := status(t, s, a); got.Status != store.TaskBlocked || got.Reason != unreachReason {
		t.Fatalf("a = %s %q", got.Status, got.Reason)
	}
	if h, ok := runHold(t, s, root); ok {
		t.Fatalf("run hold without Reach = %+v, want none", h)
	}
}
