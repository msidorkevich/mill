package scheduler

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

func TestRateLimitedTaskDroppedDuringLimitWaitIsSkipped(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s)
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local)
	f.limits[a] = start.Add(time.Hour - LimitResetSlack)
	clock := &limitWaitClock{now: start}
	// The operator drops a while the run waits for the reset.
	var dropOnce sync.Once
	var dropErr error
	sleep := func(ctx context.Context, d time.Duration) error {
		dropOnce.Do(func() { dropErr = s.SetTaskStatus(ctx, a, store.TaskDropped, "", "dropped by the operator") })
		return clock.Sleep(ctx, d)
	}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 1, RunTask: f.run, Out: out,
		Now: clock.Now, Sleep: sleep, LimitPollInterval: 10 * time.Minute}
	res, err := sch.RunGoal(ctx, g, Options{WaitOnLimit: true})
	if dropErr != nil {
		t.Fatalf("drop %s: %v", a, dropErr)
	}
	if err != nil {
		t.Fatalf("RunGoal error = %v, want the run to continue past the dropped task\n%s", err, out)
	}
	if res.Status != store.GoalDone {
		t.Fatalf("goal = %+v, want done (a dropped, b verified)\n%s", res, out)
	}
	if got := status(t, s, a); got.Status != store.TaskDropped {
		t.Errorf("a = %+v, want still dropped", got)
	}
	if got := status(t, s, b); got.Status != store.TaskVerified {
		t.Errorf("b = %+v, want verified", got)
	}
	if !strings.Contains(out.String(), a+": not resumed after the usage limit reset: it is dropped now") {
		t.Fatalf("output does not log the skipped task:\n%s", out)
	}
	if strings.Contains(out.String(), a+": back to pending") {
		t.Fatalf("the dropped task was set back to pending:\n%s", out)
	}
}
