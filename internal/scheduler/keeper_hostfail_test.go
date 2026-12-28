package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

const khfDown = "herdr server does not answer"

// khfCheck is an Options.HostCheck that fails until open is closed; calls counts its calls.
type khfCheck struct {
	open  chan struct{}
	calls atomic.Int64
}

func newKhfCheck() *khfCheck { return &khfCheck{open: make(chan struct{})} }

func (c *khfCheck) check(ctx context.Context) error {
	c.calls.Add(1)
	select {
	case <-c.open:
		return nil
	default:
		return errors.New(khfDown)
	}
}

// khfHostErr is a keeper step's error marked as a host failure.
func khfHostErr() error { return fmt.Errorf("run the gate: %w", host.ErrHost) }

// khfWaitHeld waits for the host hold to be recorded, then for HostCheck to be called twice
// more: the run has passed its loop while held, where it would have started work.
func khfWaitHeld(t *testing.T, s *store.Store, root string, c *khfCheck, ended testenv.End) {
	t.Helper()
	testenv.EventuallyUntil(t, "the host hold to be recorded", func() bool {
		_, ok := runHold(t, s, root)
		return ok
	}, ended)
	hold, _ := runHold(t, s, root)
	if hold.Kind != store.RunHoldHost || !strings.Contains(hold.What, khfDown) {
		t.Fatalf("run hold = %+v, want a host hold naming %q", hold, khfDown)
	}
	n := c.calls.Load()
	testenv.EventuallyUntil(t, "the host to be checked again while held", func() bool {
		return c.calls.Load() >= n+2
	}, ended)
}

func TestKeeperHostFailureHoldsRunUntilHostWorksThenRunsItemAgain(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	s, g, k, id := kwGoal(t, store.KeeperWorkGate, task{id: "a"})
	a := store.TaskID(g, "a")
	f := newFake(s)
	kw := newFakeKeeperWork(s)
	kw.release <- khfHostErr()
	c := newKhfCheck()
	out := &syncBuf{}
	// One in flight: the keeper item starts first and a waits for it.
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 1, RunTask: f.run, Out: out, Sleep: pollSleep}
	ch, ended := swsRunAllAsync(context.Background(), sch, RunOptions{Goal: g, KeeperWork: kw, PollInterval: time.Millisecond,
		Options: Options{RepoDir: root, HostCheck: c.check}})

	if w := kw.swsWaitStart(t, ended); w.ID != id {
		t.Fatalf("started keeper work %d, want %d", w.ID, id)
	}
	khfWaitHeld(t, s, root, c, ended)
	f.noStart(t)
	select {
	case w := <-kw.started:
		t.Fatalf("keeper work %d started while held", w.ID)
	default:
	}
	if got := kwItem(t, s, id); got.State != store.KeeperWorkQueued {
		t.Fatalf("keeper work = %s, want queued again while held", got.State)
	}
	if tk, err := s.GetTask(context.Background(), k); err != nil || tk.Status != store.TaskVerified {
		t.Fatalf("task %s = %+v (%v), want still verified", k, tk, err)
	}

	close(c.open)
	if w := kw.swsWaitStart(t, ended); w.ID != id {
		t.Fatalf("started keeper work %d after the hold, want %d", w.ID, id)
	}
	if hold, ok := runHold(t, s, root); ok {
		t.Fatalf("run hold = %+v after the host worked, want none", hold)
	}
	kw.release <- nil
	r := waitUnreachRun(t, ch, out)
	if r.err != nil {
		t.Fatalf("Run: %v\n%s", r.err, out)
	}
	if got := kwItem(t, s, id); got.State != store.KeeperWorkDone {
		t.Fatalf("keeper work = %s %q, want done", got.State, got.Outcome)
	}
	if got := f.starts(a); got != 1 {
		t.Fatalf("%s started %d times, want once after the hold", a, got)
	}
	if tk, err := s.GetTask(context.Background(), k); err != nil || tk.Status != store.TaskVerified {
		t.Fatalf("task %s = %+v (%v), want still verified", k, tk, err)
	}
}

func TestKeeperHostFailureCheckPassingRetriesItemWithoutHold(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	s, g, k, id := kwGoal(t, store.KeeperWorkGate)
	f := newFake(s)
	kw := newFakeKeeperWork(s)
	kw.release <- khfHostErr()
	var calls atomic.Int64
	check := func(ctx context.Context) error {
		n := calls.Add(1)
		if hold, ok := runHold(t, s, root); ok {
			t.Errorf("HostCheck call %d: run hold = %+v, want none", n, hold)
		}
		return nil
	}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 1, RunTask: f.run, Out: out, Sleep: pollSleep}
	ch, ended := swsRunAllAsync(context.Background(), sch, RunOptions{Goal: g, KeeperWork: kw, PollInterval: time.Millisecond,
		Options: Options{RepoDir: root, HostCheck: check}})

	kw.swsWaitStart(t, ended)
	if w := kw.swsWaitStart(t, ended); w.ID != id {
		t.Fatalf("started keeper work %d on the next pass, want %d", w.ID, id)
	}
	if hold, ok := runHold(t, s, root); ok {
		t.Fatalf("run hold = %+v, want none", hold)
	}
	kw.release <- nil
	r := waitUnreachRun(t, ch, out)
	if r.err != nil {
		t.Fatalf("Run: %v\n%s", r.err, out)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("HostCheck called %d times, want once", got)
	}
	if got := kwItem(t, s, id); got.State != store.KeeperWorkDone {
		t.Fatalf("keeper work = %s %q, want done", got.State, got.Outcome)
	}
	if tk, err := s.GetTask(context.Background(), k); err != nil || tk.Status != store.TaskVerified {
		t.Fatalf("task %s = %+v (%v), want still verified", k, tk, err)
	}
}

func TestKeeperHostFailureOfOutsideStepHoldsRunUntilHostWorks(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	s, g := newGoal(t, task{id: "a"})
	a := store.TaskID(g, "a")
	f := newFake(s)
	c := newKhfCheck()
	kh := &KeeperHost{}
	// The merge timer's keeper pass failed on the host before the scheduler's first pass.
	kh.Failed(khfHostErr())
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Out: out, Sleep: pollSleep}
	ch, ended := swsRunAllAsync(context.Background(), sch, RunOptions{Goal: g, PollInterval: time.Millisecond,
		Options: Options{RepoDir: root, HostCheck: c.check, KeeperHost: kh}})

	khfWaitHeld(t, s, root, c, ended)
	if !kh.Held() {
		t.Fatal("KeeperHost.Held = false while the run is held, want true")
	}
	f.noStart(t)

	close(c.open)
	r := waitUnreachRun(t, ch, out)
	if r.err != nil {
		t.Fatalf("Run: %v\n%s", r.err, out)
	}
	if hold, ok := runHold(t, s, root); ok {
		t.Fatalf("run hold = %+v after the host worked, want none", hold)
	}
	if kh.Held() {
		t.Fatal("KeeperHost.Held = true after the host worked, want false")
	}
	if got := f.starts(a); got != 1 {
		t.Fatalf("%s started %d times, want once after the hold", a, got)
	}
}
