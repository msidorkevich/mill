package scheduler

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// retryHeldTask leaves task id approved and held, from verified, for a flaky gate. An earlier
// attempt of it was blocked by a flaky gate and by its starting point too.
func retryHeldTask(t *testing.T, s *store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	baseCheckBlockOnBase(t, s, id)
	flakyRetryBlock(t, s, id)
	for _, st := range []string{store.TaskRunning, store.TaskVerified} {
		if err := s.SetTaskStatus(ctx, id, st, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SaveBranch(ctx, store.Branch{TaskID: id, Name: "mill/" + id, Base: "main", HeadSHA: "h1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveTask(ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.HoldFlaky(ctx, id, store.TaskVerified, "flaky", store.GateFlakyBlockedData{Phase: "sync", Head: "h1"}); err != nil {
		t.Fatal(err)
	}
}

// retryHeldRun runs s with RetryBlocked. Reprepare restores the held tasks, except those in
// stay, and lists the tasks it was called for. BringUpToDate and BaseCheck must not be called
// for a task in held.
func retryHeldRun(t *testing.T, s *store.Store, f *fake, held, stay []string) (reprepared []string, out string) {
	t.Helper()
	up, base := &baseCheckRecorder{}, &baseCheckRecorder{}
	buf := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Sleep: pollSleep, Out: buf}
	waitAll(t, runAll(context.Background(), sch, RunOptions{Options: Options{
		RetryBlocked: true, BringUpToDate: up.check, BaseCheck: base.check,
		Reprepare: func(ctx context.Context, tk store.Task) error {
			reprepared = append(reprepared, tk.ID)
			if tk.Status != store.TaskBlocked || tk.RestackBlockedFrom != store.TaskVerified || !tk.Approved {
				t.Errorf("Reprepare got %+v, want the held task", tk)
			}
			if slices.Contains(stay, tk.ID) {
				return nil
			}
			return s.SetTaskStatus(ctx, tk.ID, tk.RestackBlockedFrom, "", "")
		},
	}}))
	for _, id := range append(up.called(), base.called()...) {
		if slices.Contains(held, id) {
			t.Errorf("the held task %s was also prepared as one blocked at its gate", id)
		}
	}
	return reprepared, buf.String()
}

func TestRetryHeldTaskKeepsItsApprovalAndGetsItsStatusBack(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	retryHeldTask(t, s, a)
	f := newFake(s)
	got, out := retryHeldRun(t, s, f, []string{a}, nil)
	if !slices.Equal(got, []string{a}) {
		t.Errorf("re-prepared %v, want %s", got, a)
	}
	if tk := status(t, s, a); tk.Status != store.TaskVerified || !tk.Approved {
		t.Errorf("a = %s, approved %v\n%s", tk.Status, tk.Approved, out)
	}
	if tk := status(t, s, b); tk.Status != store.TaskVerified || !slices.Equal(f.seen, []string{b + "=" + store.TaskPending}) {
		t.Errorf("b = %s, ran %v; want only b run\n%s", tk.Status, f.seen, out)
	}
}

func TestRetryHeldTaskWaitsForItsDependencyAndStaysHeld(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}}, task{id: "c", deps: []string{"b"}})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	retryHeldTask(t, s, b)
	retryHeldTask(t, s, c)
	f := newFake(s) // a is pending
	got, out := retryHeldRun(t, s, f, []string{b, c}, nil)
	if !slices.Equal(got, []string{b, c}) {
		t.Errorf("re-prepared %v, want %s and %s\n%s", got, b, c, out)
	}
	if !slices.Equal(f.seen, []string{a + "=" + store.TaskPending}) {
		t.Errorf("ran %v, want only a", f.seen)
	}
	for _, id := range []string{b, c} {
		if tk := status(t, s, id); tk.Status != store.TaskVerified || !tk.Approved {
			t.Errorf("%s = %s, approved %v\n%s", id, tk.Status, tk.Approved, out)
		}
	}
}

func TestRetryHeldTaskWhoseDependencyStaysHeldIsLeftHeld(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	retryHeldTask(t, s, a)
	retryHeldTask(t, s, b)
	f := newFake(s)
	got, out := retryHeldRun(t, s, f, []string{a, b}, []string{a})
	if !slices.Equal(got, []string{a}) || len(f.seen) != 0 {
		t.Errorf("re-prepared %v and ran %v, want only %s re-prepared", got, f.seen, a)
	}
	for _, id := range []string{a, b} {
		if tk := status(t, s, id); tk.RestackBlockedFrom != store.TaskVerified || !tk.Approved {
			t.Errorf("%s = %+v, want it held\n%s", id, tk, out)
		}
	}
	if !strings.Contains(out, a+": blocked: flaky") {
		t.Errorf("output does not say why %s is blocked:\n%s", a, out)
	}
}
