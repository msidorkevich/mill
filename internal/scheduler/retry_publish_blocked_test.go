package scheduler

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// rtpBlock leaves task id approved and blocked by a failed publish.
func rtpBlock(t *testing.T, s *store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	for _, st := range []string{store.TaskRunning, store.TaskVerified} {
		if err := s.SetTaskStatus(ctx, id, st, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ApproveTask(ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.BlockPublish(ctx, id, 0, "old publish failure"); err != nil {
		t.Fatal(err)
	}
}

// rtpReprepare returns a Reprepare that publishes its task, or blocks one in fail again, and
// lists the tasks it was called for. It checks that the task is claimed and still blocked with
// its approval.
func rtpReprepare(t *testing.T, s *store.Store, got *[]string, fail ...string) func(context.Context, store.Task) error {
	return func(ctx context.Context, tk store.Task) error {
		*got = append(*got, tk.ID)
		if tk.Status != store.TaskBlocked || tk.PublishBlocked != 1 || !tk.Approved {
			t.Errorf("Reprepare got %+v, want the publish-blocked task", tk)
		}
		if err := s.ClaimTasks(ctx, store.NewClaimer("other"), []string{tk.ID}); err == nil {
			t.Errorf("%s is not claimed while it is re-prepared", tk.ID)
		}
		if slices.Contains(fail, tk.ID) {
			return s.BlockPublish(ctx, tk.ID, 0, "new failure")
		}
		return s.SetTaskStatus(ctx, tk.ID, store.TaskPublished, "", "")
	}
}

func TestRetryPublishBlockedTaskIsPublishedWithoutARun(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}}, task{id: "c"})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	rtpBlock(t, s, b) // a is pending: b waits for it
	if err := s.SetTaskStatus(context.Background(), c, store.TaskBlocked, "", "its gate failed"); err != nil {
		t.Fatal(err)
	}
	f, buf := newFake(s), &syncBuf{}
	var got []string
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Sleep: pollSleep, Out: buf}
	waitAll(t, runAll(context.Background(), sch, RunOptions{Options: Options{RetryBlocked: true, Reprepare: rtpReprepare(t, s, &got)}}))
	if !slices.Equal(got, []string{b}) {
		t.Errorf("re-prepared %v, want %s", got, b)
	}
	slices.Sort(f.seen)
	if want := []string{a + "=" + store.TaskPending, c + "=" + store.TaskPending}; !slices.Equal(f.seen, want) {
		t.Errorf("ran %v, want %v", f.seen, want)
	}
	if tk := status(t, s, b); tk.Status != store.TaskPublished || !tk.Approved {
		t.Errorf("b = %s, approved %v\n%s", tk.Status, tk.Approved, buf.String())
	}
	if out := buf.String(); !strings.Contains(out, b+": published; retried without a new attempt") || strings.Contains(out, "gate passed") {
		t.Errorf("output:\n%s", out)
	}
}

func TestRetryPublishBlockedTaskWhoseMoveFailsStaysBlocked(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"})
	a := store.TaskID(g, "a")
	rtpBlock(t, s, a)
	f, buf := newFake(s), &syncBuf{}
	var got []string
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Sleep: pollSleep, Out: buf}
	waitAll(t, runAll(context.Background(), sch, RunOptions{Options: Options{RetryBlocked: true, Reprepare: rtpReprepare(t, s, &got, a)}}))
	if len(got) != 1 || len(f.seen) != 0 {
		t.Errorf("re-prepared %v and ran %v, want a re-prepared once and nothing run", got, f.seen)
	}
	if tk := status(t, s, a); tk.Status != store.TaskBlocked || tk.PublishBlocked != 1 || !tk.Approved || tk.Reason != "new failure" {
		t.Errorf("a = %+v", tk)
	}
	if !strings.Contains(buf.String(), a+": blocked: new failure") {
		t.Errorf("output lacks the new reason:\n%s", buf.String())
	}
}

func TestRetryRequestPublishBlockedTaskIsPublishedByTheRunningRun(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	rtpBlock(t, s, b)
	f := newFake(s)
	var got []string
	var requested atomic.Bool
	f.decide = func(id string) (string, string, error) {
		// The run has started a; the request is taken by a later poll of the same run.
		if id == a && !requested.Swap(true) {
			if _, err := s.RequestRetry(context.Background(), g); err != nil {
				t.Error(err)
			}
		}
		return store.TaskVerified, "", nil
	}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Sleep: pollSleep, Out: &syncBuf{}}
	waitAll(t, runAll(context.Background(), sch, RunOptions{Goal: g, Options: Options{Reprepare: rtpReprepare(t, s, &got)}}))
	if !slices.Equal(got, []string{b}) || !slices.Equal(f.seen, []string{a + "=" + store.TaskPending}) {
		t.Errorf("re-prepared %v, ran %v; want b re-prepared and only a run", got, f.seen)
	}
	if tk := status(t, s, b); tk.Status != store.TaskPublished {
		t.Errorf("b = %s: %s", tk.Status, tk.Reason)
	}
}
