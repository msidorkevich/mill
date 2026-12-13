package scheduler

import (
	"context"
	"slices"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func TestDependentDoesNotStartWhenDependencyIsReopenedAfterThePollReadIt(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	ctx := context.Background()
	// a is verified; b was blocked by its gate failing on its starting point, so the retry
	// checks b's base in the poll after the poll has read a as verified and before b starts.
	for _, st := range []string{store.TaskRunning, store.TaskVerified} {
		if err := s.SetTaskStatus(ctx, a, st, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetTaskStatus(ctx, b, store.TaskRunning, store.PhaseImplement, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, EventGateBaseFailing, g, b, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, b, store.TaskBlocked, store.PhaseGate, "fails on the starting point too"); err != nil {
		t.Fatal(err)
	}
	f := newFake(s)
	out := &syncBuf{}
	checks := 0
	o := Options{RetryBlocked: true,
		// a is reopened right there, so the poll's view of a is stale when b would start.
		BaseCheck: func(ctx context.Context, tk store.Task) (string, error) {
			if tk.ID != b {
				t.Errorf("base check of %s, want only %s", tk.ID, b)
				return "", nil
			}
			checks++
			return "", s.SetTaskStatus(ctx, a, store.TaskPending, "", "changes requested")
		}}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Out: out, Sleep: pollSleep}
	r := wait(t, runAsync(ctx, sch, g, o), out.String, func() string { return taskStates(s, a, b) })
	log := out.String()
	if r.err != nil || r.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", r.res, r.err, log)
	}
	if checks != 1 {
		t.Fatalf("base check of %s ran %d times, want 1\n%s", b, checks, log)
	}
	f.mu.Lock()
	seen := slices.Clone(f.seen)
	f.mu.Unlock()
	// b runs once, after a ran again; never while a is pending.
	if want := []string{a + "=" + store.TaskPending, b + "=" + store.TaskPending}; !slices.Equal(seen, want) {
		t.Fatalf("runs = %v, want %v\n%s", seen, want, log)
	}
	reverified := nthStatusEventSeq(t, s, a, func(st string) bool { return st == store.TaskVerified }, 2)
	started := nthStatusEventSeq(t, s, b, func(st string) bool { return st == store.TaskRunning }, 2)
	if reverified == 0 || started == 0 || started < reverified {
		t.Errorf("%s started (event %d) before %s was verified again (event %d)\n%s", b, started, a, reverified, log)
	}
}
