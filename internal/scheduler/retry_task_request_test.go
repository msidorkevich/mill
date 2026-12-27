package scheduler

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// rtrRequestOnStart returns a decide func for the fake runner that, when task first starts,
// records a retry request for task req, so the request is taken by a later poll of the run.
func rtrRequestOnStart(t *testing.T, s *store.Store, first, req string) func(string) (string, string, error) {
	var requested atomic.Bool
	return func(id string) (string, string, error) {
		if id == first && !requested.Swap(true) {
			if _, err := s.RequestTaskRetry(context.Background(), req); err != nil {
				t.Error(err)
			}
		}
		return store.TaskVerified, "", nil
	}
}

func rtrNoRequestsLeft(t *testing.T, s *store.Store) {
	t.Helper()
	left, err := s.RetryRequests(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("retry requests left: %+v", left)
	}
}

func TestRetryTaskRequestRetriesOnlyThatTask(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c"})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	for _, id := range []string{b, c} {
		if err := s.SetTaskStatus(context.Background(), id, store.TaskBlocked, "", "its gate failed"); err != nil {
			t.Fatal(err)
		}
	}
	f, buf := newFake(s), &syncBuf{}
	f.decide = rtrRequestOnStart(t, s, a, b)
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Sleep: pollSleep, Out: buf}
	waitAll(t, runAll(context.Background(), sch, RunOptions{Goal: g}))
	if want := []string{a + "=" + store.TaskPending, b + "=" + store.TaskPending}; !slices.Equal(f.seen, want) {
		t.Errorf("ran %v, want %v\n%s", f.seen, want, buf.String())
	}
	if tk := status(t, s, b); tk.Status != store.TaskVerified {
		t.Errorf("b = %s: %s", tk.Status, tk.Reason)
	}
	if tk := status(t, s, c); tk.Status != store.TaskBlocked || tk.Reason != "its gate failed" {
		t.Errorf("c = %s: %s, want it still blocked", tk.Status, tk.Reason)
	}
	if out := buf.String(); !strings.Contains(out, b+": back to pending") || strings.Contains(out, c+": back to pending") {
		t.Errorf("output:\n%s", out)
	}
	rtrNoRequestsLeft(t, s)
}

func TestRetryTaskRequestPublishBlockedTaskKeepsItsApproval(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c"})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	rtpBlock(t, s, b)
	rtpBlock(t, s, c)
	f, buf := newFake(s), &syncBuf{}
	f.decide = rtrRequestOnStart(t, s, a, b)
	var got []string
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Sleep: pollSleep, Out: buf}
	waitAll(t, runAll(context.Background(), sch, RunOptions{Goal: g, Options: Options{Reprepare: rtpReprepare(t, s, &got)}}))
	if !slices.Equal(got, []string{b}) || !slices.Equal(f.seen, []string{a + "=" + store.TaskPending}) {
		t.Errorf("re-prepared %v, ran %v; want only b re-prepared and only a run\n%s", got, f.seen, buf.String())
	}
	if tk := status(t, s, b); tk.Status != store.TaskPublished || !tk.Approved {
		t.Errorf("b = %s, approved %v", tk.Status, tk.Approved)
	}
	if tk := status(t, s, c); tk.Status != store.TaskBlocked || tk.PublishBlocked != 1 || !tk.Approved {
		t.Errorf("c = %+v, want it still publish-blocked", tk)
	}
	rtrNoRequestsLeft(t, s)
}

func TestRetryTaskRequestForTaskNoLongerBlockedIsConsumed(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	for _, st := range []string{store.TaskRunning, store.TaskVerified} {
		if err := s.SetTaskStatus(context.Background(), b, st, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	f, buf := newFake(s), &syncBuf{}
	f.decide = rtrRequestOnStart(t, s, a, b)
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Sleep: pollSleep, Out: buf}
	waitAll(t, runAll(context.Background(), sch, RunOptions{Goal: g}))
	if want := []string{a + "=" + store.TaskPending}; !slices.Equal(f.seen, want) {
		t.Errorf("ran %v, want %v", f.seen, want)
	}
	if tk := status(t, s, b); tk.Status != store.TaskVerified {
		t.Errorf("b = %s: %s", tk.Status, tk.Reason)
	}
	if want := "retry request for " + b + ": it is " + store.TaskVerified + "; nothing to retry"; !strings.Contains(buf.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, buf.String())
	}
	rtrNoRequestsLeft(t, s)
}
