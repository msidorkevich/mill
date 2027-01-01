package scheduler

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// anhStep is a fake BaseCheck, BringUpToDate and Reprepare: it records its calls and answers
// each with what fail says for that call (counted from 1).
type anhStep struct {
	fail func(call int) error

	mu    sync.Mutex
	calls []store.Task
}

func (a *anhStep) reprepare(_ context.Context, t store.Task) error {
	a.mu.Lock()
	a.calls = append(a.calls, t)
	n := len(a.calls)
	a.mu.Unlock()
	return a.fail(n)
}

func (a *anhStep) check(ctx context.Context, t store.Task) (string, error) {
	if err := a.reprepare(ctx, t); err != nil {
		return err.Error(), nil
	}
	return "", nil
}

func (a *anhStep) called() []store.Task {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.calls)
}

// anhRun is a run retrying c, which depends on b, which depends on a. d depends on nothing.
type anhRun struct {
	s          *store.Store
	g          string
	a, b, c, d string
	f          *fake
	step       *anhStep
	slots      *AgentSlots
	sleeps     *ssSleeper
	out        *syncBuf
	ch         chan runResult
	ended      testenv.End
}

// anhNew makes the goal; the attempts of the tasks in hold (by plan id) wait for a release.
func anhNew(t *testing.T, hold ...string) *anhRun {
	t.Helper()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}}, task{id: "c", deps: []string{"b"}}, task{id: "d"})
	r := &anhRun{s: s, g: g, a: store.TaskID(g, "a"), b: store.TaskID(g, "b"), c: store.TaskID(g, "c"), d: store.TaskID(g, "d"),
		slots: NewAgentSlots(3), sleeps: &ssSleeper{}, out: &syncBuf{}}
	for i, id := range hold {
		hold[i] = store.TaskID(g, id)
	}
	r.f = newFake(s, hold...)
	// The answer of the real checks while a is not finished.
	r.step = &anhStep{fail: func(int) error {
		tk, err := s.GetTask(context.Background(), r.a)
		if err != nil || store.Done(tk.Status) {
			return err
		}
		return errors.New("dependency a is " + tk.Status + ", so it cannot be restacked")
	}}
	return r
}

func (r *anhRun) anhStart(o Options) {
	o.RetryBlocked = true
	sch := &Scheduler{Store: r.s, MaxParallel: 3, Slots: r.slots, RunTask: r.f.run, Sleep: r.sleeps.sleep, Out: r.out}
	r.ch, r.ended = swsRunGoal(context.Background(), sch, r.g, o)
}

func (r *anhRun) anhStarts(t *testing.T, ids ...string) {
	t.Helper()
	var got []string
	for range ids {
		got = append(got, r.f.waitStartUntil(t, r.ended))
	}
	slices.Sort(got)
	if !slices.Equal(got, ids) {
		t.Fatalf("started %v, want %v\n%s", got, ids, r.out.String())
	}
}

// anhHeld waits until c is held for ancestor and checks that it stays so over several polls:
// pending with the reason, no claim, and the step called calls times in all.
func (r *anhRun) anhHeld(t *testing.T, ancestor string, calls int) {
	t.Helper()
	want := "waiting for " + ancestor + " to be published again"
	swrAwait(t, r.s, r.c, want, r.ended)
	r.sleeps.ssAwaitWaits(t, 5, r.ended)
	if tk := status(t, r.s, r.c); tk.Status != store.TaskPending || tk.WaitReason != want {
		t.Fatalf("c = %s, reason %q, wait reason %q; want pending, %q", tk.Status, tk.Reason, tk.WaitReason, want)
	}
	claims, err := r.s.ClaimedTasks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := claims[r.c]; ok {
		t.Errorf("c is claimed while held")
	}
	if got := len(r.step.called()); got != calls {
		t.Errorf("the step was called %d times, want %d", got, calls)
	}
	if n := strings.Count(r.out.String(), r.c+": "+want); n != 1 {
		t.Errorf("the hold was logged %d times, want once:\n%s", n, r.out.String())
	}
}

// anhFreeSlots checks how many of the run's three agent slots are free.
func (r *anhRun) anhFreeSlots(t *testing.T, want int) {
	t.Helper()
	var held []func()
	for {
		release, ok := r.slots.TryTake()
		if !ok {
			break
		}
		held = append(held, release)
	}
	for _, release := range held {
		release()
	}
	if len(held) != want {
		t.Errorf("%d agent slots are free, want %d", len(held), want)
	}
}

func (r *anhRun) anhEnd(t *testing.T, want string) {
	t.Helper()
	if res := wait(t, r.ch, r.out.String); res.err != nil || res.res.Status != want {
		t.Fatalf("RunGoal = %+v, %v; want %s\n%s", res.res, res.err, want, r.out.String())
	}
}

// anhChecks are the two checks before a retried task starts, each with the block it follows.
var anhChecks = []struct {
	name  string
	block func(t *testing.T, s *store.Store, id string)
	opts  func(a *anhStep) Options
}{
	{"BaseCheck", baseCheckBlockOnBase, func(a *anhStep) Options { return Options{BaseCheck: a.check} }},
	{"BringUpToDate", flakyRetryBlock, func(a *anhStep) Options { return Options{BringUpToDate: a.check} }},
}

func TestAncestorHoldChecksAgainOnceTheAncestorIsDone(t *testing.T) {
	t.Parallel()
	for _, k := range anhChecks {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			r := anhNew(t, "a")
			setStatuses(t, r.s, store.TaskPublished, r.b)
			setStatuses(t, r.s, store.TaskVerified, r.d)
			k.block(t, r.s, r.c)
			r.anhStart(k.opts(r.step))
			r.anhStarts(t, r.a)
			r.anhHeld(t, r.a, 1)
			r.anhFreeSlots(t, 2) // a holds the third

			r.f.release[r.a] <- store.TaskVerified
			r.anhStarts(t, r.c)
			r.anhEnd(t, store.GoalDone)
			if got := len(r.step.called()); got != 2 {
				t.Errorf("the check was called %d times, want 2", got)
			}
			if tk := status(t, r.s, r.c); tk.Status != store.TaskVerified || tk.WaitReason != "" {
				t.Errorf("c = %s, wait reason %q; want verified, none", tk.Status, tk.WaitReason)
			}
		})
	}
}

func TestAncestorHoldLastsWhileTheAncestorIsBlocked(t *testing.T) {
	t.Parallel()
	for _, ends := range []string{store.TaskBlocked, store.TaskFailed} {
		t.Run(ends, func(t *testing.T) {
			t.Parallel()
			r := anhNew(t, "a", "d")
			setStatuses(t, r.s, store.TaskPublished, r.b)
			baseCheckBlockOnBase(t, r.s, r.c)
			r.anhStart(Options{BaseCheck: r.step.check})
			r.anhStarts(t, r.a, r.d)
			r.anhHeld(t, r.a, 1)

			r.f.release[r.a] <- ends
			testenv.EventuallyUntil(t, "a to be "+ends, func() bool {
				tk, err := r.s.GetTask(context.Background(), r.a)
				return err == nil && tk.Status == ends
			}, r.ended)
			r.anhHeld(t, r.a, 1)

			if err := r.s.SetTaskStatus(context.Background(), r.a, store.TaskPending, "", "retried"); err != nil {
				t.Fatal(err)
			}
			r.anhStarts(t, r.a)
			r.f.release[r.a] <- store.TaskVerified
			r.anhStarts(t, r.c)
			r.f.release[r.d] <- store.TaskVerified
			r.anhEnd(t, store.GoalDone)
		})
	}
}

func TestAncestorHoldDoesNotKeepAnIdleRunGoing(t *testing.T) {
	t.Parallel()
	r := anhNew(t, "a")
	setStatuses(t, r.s, store.TaskPublished, r.b)
	setStatuses(t, r.s, store.TaskVerified, r.d)
	baseCheckBlockOnBase(t, r.s, r.c)
	r.anhStart(Options{BaseCheck: r.step.check})
	r.anhStarts(t, r.a)
	r.anhHeld(t, r.a, 1)
	r.f.release[r.a] <- store.TaskBlocked
	r.anhEnd(t, store.GoalBlocked)
	if tk := status(t, r.s, r.c); tk.Status != store.TaskPending || tk.WaitReason != "" {
		t.Errorf("c = %s, wait reason %q; want pending, none", tk.Status, tk.WaitReason)
	}
	if got := len(r.step.called()); got != 1 {
		t.Errorf("BaseCheck was called %d times, want 1", got)
	}
}

// anhStale gives a, b and c branches, c's without b's head, so c is re-prepared before it starts,
// and makes the first Reprepare fail after b was sent back.
func (r *anhRun) anhStale(t *testing.T) Options {
	t.Helper()
	re := newRepo(t)
	re.branch(r.s, r.a, "mill/a", re.git("rev-parse", "main"))
	re.branch(r.s, r.b, "mill/b", re.git("rev-parse", "mill/a"))
	re.branch(r.s, r.c, "mill/c", re.git("rev-parse", "mill/b"))
	re.commit("mill/b", "b2.txt")
	re.git("checkout", "-q", "main")
	r.step.fail = func(call int) error {
		if call > 1 {
			return nil
		}
		if err := r.s.SetTaskStatus(context.Background(), r.b, store.TaskPending, "", "sent back"); err != nil {
			return err
		}
		return errors.New("dependency b is pending")
	}
	return Options{Reprepare: r.step.reprepare, RepoDir: re.dir, BaseBranch: "main"}
}

func TestAncestorHoldAfterReprepareFailedAtTheRetry(t *testing.T) {
	t.Parallel()
	r := anhNew(t, "b")
	o := r.anhStale(t)
	setStatuses(t, r.s, store.TaskVerified, r.a, r.b, r.d)
	setStatuses(t, r.s, store.TaskBlocked, r.c)
	r.anhStart(o)
	r.anhStarts(t, r.b)
	r.anhHeld(t, r.b, 1)
	r.f.release[r.b] <- store.TaskVerified
	r.anhStarts(t, r.c)
	r.anhEnd(t, store.GoalDone)
	if got := len(r.step.called()); got != 2 {
		t.Errorf("Reprepare was called %d times, want 2", got)
	}
}

// The dependency is sent back after the poll read it as done, with nothing else running: the
// goal does not end, and the second Reprepare gets the restack block of the first.
func TestAncestorHoldAfterReprepareFailedRightBeforeTheStart(t *testing.T) {
	t.Parallel()
	r := anhNew(t, "b")
	o := r.anhStale(t)
	setStatuses(t, r.s, store.TaskVerified, r.a, r.c, r.d)
	if err := r.s.BlockRestack(context.Background(), r.c, store.TaskVerified, "restacking conflicts"); err != nil {
		t.Fatal(err)
	}
	setStatuses(t, r.s, store.TaskBlocked, r.b)
	r.anhStart(o)
	r.anhStarts(t, r.b)
	r.f.release[r.b] <- store.TaskVerified
	r.anhStarts(t, r.b)
	r.anhHeld(t, r.b, 1)
	r.f.release[r.b] <- store.TaskVerified
	r.anhStarts(t, r.c)
	r.anhEnd(t, store.GoalDone)
	calls := r.step.called()
	if len(calls) != 2 {
		t.Fatalf("Reprepare was called %d times, want 2", len(calls))
	}
	for i, tk := range calls {
		if tk.RestackBlockedFrom != store.TaskVerified {
			t.Errorf("call %d got RestackBlockedFrom %q, want verified", i+1, tk.RestackBlockedFrom)
		}
	}
}

func TestAncestorHoldIsNotTakenWhenNoAncestorIsBeingRedone(t *testing.T) {
	t.Parallel()
	for a, via := range map[string][]string{
		store.TaskLanded:  {store.TaskLanded},
		store.TaskBlocked: {store.TaskPending, store.TaskRunning, store.TaskBlocked},
		store.TaskFailed:  {store.TaskPending, store.TaskRunning, store.TaskFailed},
	} {
		for _, k := range anhChecks {
			t.Run(a+"/"+k.name, func(t *testing.T) {
				t.Parallel()
				r := anhNew(t)
				setStatuses(t, r.s, store.TaskPublished, r.a, r.b)
				setStatuses(t, r.s, store.TaskVerified, r.d)
				k.block(t, r.s, r.c)
				// a leaves published during the check, so the retry does not put it back to pending.
				r.step.fail = func(int) error {
					for _, to := range via {
						if err := r.s.SetTaskStatus(context.Background(), r.a, to, "", "changed"); err != nil {
							return err
						}
					}
					return errors.New("the check says no")
				}
				r.anhStart(k.opts(r.step))
				r.anhEnd(t, store.GoalBlocked)
				if tk := status(t, r.s, r.c); tk.Status != store.TaskBlocked || tk.Reason != "the check says no" {
					t.Errorf("c = %s (%s), want blocked with the check's reason", tk.Status, tk.Reason)
				}
				if got := len(r.step.called()); got != 1 {
					t.Errorf("the check was called %d times, want 1", got)
				}
			})
		}
	}
}
