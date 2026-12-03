package scheduler

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// limitWaitClock is a fake wall clock; its sleep advances it by the requested duration, and
// on the first call it first jumps jump further ahead, as a sleeping Mac would.
type limitWaitClock struct {
	mu    sync.Mutex
	now   time.Time
	jump  time.Duration
	slept []time.Duration
}

func (c *limitWaitClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *limitWaitClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.slept) == 0 {
		c.now = c.now.Add(c.jump)
	}
	c.slept = append(c.slept, d)
	c.now = c.now.Add(d)
	return nil
}

func (c *limitWaitClock) sleeps() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.slept...)
}

func limitWaitSum(ds []time.Duration) time.Duration {
	var sum time.Duration
	for _, d := range ds {
		sum += d
	}
	return sum
}

func TestWaitOnLimitEndsAtFirstPollAfterClockJump(t *testing.T) {
	t.Parallel()
	const slice = 30 * time.Millisecond
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s)
	start := time.Date(2026, 11, 22, 10, 0, 0, 0, time.Local)
	f.limits[a] = start.Add(time.Hour - LimitResetSlack)
	clock := &limitWaitClock{now: start, jump: 2 * time.Hour}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Out: out,
		Now: clock.Now, Sleep: clock.Sleep, LimitPollInterval: slice}
	res, err := sch.RunGoal(context.Background(), g, Options{WaitOnLimit: true})
	if err != nil || res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", res, err, out)
	}
	slept := clock.sleeps()
	// The first slice ends past the reset (the clock jumped), so the next poll stops the wait.
	if len(slept) != 1 {
		t.Fatalf("limit-wait sleeps = %v, want exactly one (the jump ends the wait at the next poll)", slept)
	}
	for _, d := range slept {
		if d > slice || d <= 0 {
			t.Errorf("sleep %v outside (0, %v]", d, slice)
		}
	}
	if !strings.Contains(out.String(), "waiting until 11:00 to resume") {
		t.Fatalf("output:\n%s", out)
	}
	for _, id := range []string{a, b} {
		if got := status(t, s, id); got.Status != store.TaskVerified {
			t.Errorf("%s = %+v", id, got)
		}
	}
}

func TestWaitOnLimitSleepsInSlicesUpToTheReset(t *testing.T) {
	t.Parallel()
	const slice = 30 * time.Millisecond
	s, g := newGoal(t, task{id: "a"})
	f := newFake(s)
	start := time.Date(2026, 11, 22, 10, 0, 0, 0, time.Local)
	reset := start.Add(100 * time.Millisecond)
	f.limits[store.TaskID(g, "a")] = reset.Add(-LimitResetSlack)
	clock := &limitWaitClock{now: start}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run,
		Now: clock.Now, Sleep: clock.Sleep, LimitPollInterval: slice}
	res, err := sch.RunGoal(context.Background(), g, Options{WaitOnLimit: true})
	if err != nil || res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v", res, err)
	}
	slept := clock.sleeps()
	want := []time.Duration{slice, slice, slice, 10 * time.Millisecond}
	if len(slept) != len(want) {
		t.Fatalf("sleeps = %v, want %v", slept, want)
	}
	for i := range want {
		if slept[i] != want[i] {
			t.Fatalf("sleeps = %v, want %v", slept, want)
		}
	}
	if got := limitWaitSum(slept); got != 100*time.Millisecond {
		t.Fatalf("total slept %v, want 100ms", got)
	}
}
