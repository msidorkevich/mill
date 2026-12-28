package scheduler

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// rhwGoal stores a goal with a pending task a, a publish-blocked task b and a task c blocked
// by its gate, and requests a retry of the goal.
func rhwGoal(t *testing.T) (s *store.Store, g, a, b, c string) {
	t.Helper()
	s, g = newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c"})
	a, b, c = store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	rtpBlock(t, s, b)
	ctx := context.Background()
	for _, st := range []string{store.TaskRunning, store.TaskBlocked} {
		if err := s.SetTaskStatus(ctx, c, st, "", "its gate failed"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.RequestRetry(ctx, g); err != nil {
		t.Fatal(err)
	}
	return s, g, a, b, c
}

// heldRunner is a fake KeeperWork that says whether it runs retry-held items itself.
type heldRunner struct {
	*fakeKeeperWork
	runs bool
}

func (h heldRunner) RunsRetryHeld() bool { return h.runs }

func TestRetryQueuesHeldTaskAsKeeperWorkAndStartsPendingTasksMeanwhile(t *testing.T) {
	t.Parallel()
	s, g, a, b, c := rhwGoal(t)
	f, buf := newFake(s, a, c), &syncBuf{}
	kw := newFakeKeeperWork(s)
	var got []string
	sch := &Scheduler{Store: s, MaxParallel: 2, MaxInFlight: 3, RunTask: f.run, Sleep: pollSleep, Out: buf}
	ch, ended := swsRunAll(context.Background(), sch, RunOptions{Goal: g, KeeperWork: heldRunner{kw, true}, PollInterval: time.Millisecond,
		Options: Options{Reprepare: rtpReprepare(t, s, &got)}})

	w := kw.swsWaitStart(t, ended)
	if w.Kind != store.KeeperWorkRetryHeld || w.TaskID != b || w.Reason != "retry: move and publish" {
		t.Fatalf("keeper work started %+v, want retry-held on %s (retry: move and publish)", w, b)
	}
	// The retry-held item is not released: a and c start next to it.
	started := []string{f.waitStartUntil(t, ended), f.waitStartUntil(t, ended)}
	slices.Sort(started)
	if want := []string{a, c}; !slices.Equal(started, want) {
		t.Fatalf("started %v, want %v", started, want)
	}
	if got := kwItem(t, s, w.ID); got.State != store.KeeperWorkRunning {
		t.Fatalf("retry-held item = %s while a and c run, want running", got.State)
	}
	f.release[a] <- store.TaskVerified
	f.release[c] <- store.TaskVerified
	kw.release <- nil
	waitAll(t, ch)

	if len(got) != 0 {
		t.Errorf("Reprepare called inline for %v, want none: the keeper work moves and publishes", got)
	}
	if got := kwItem(t, s, w.ID); got.State != store.KeeperWorkDone {
		t.Errorf("retry-held item = %s, want done", got.State)
	}
	if out := buf.String(); !strings.Contains(out, b+": retry queued: moved and published by keeper work") {
		t.Errorf("output lacks the queued retry:\n%s", out)
	}
	if out := buf.String(); !strings.Contains(out, c+": back to pending ("+ReasonRetry+")") {
		t.Errorf("output lacks c back to pending:\n%s", out)
	}
}

func TestRetryQueuesHeldWorkOnlyWhenTheKeeperWorkRunsItElseReprepareRunsInline(t *testing.T) {
	t.Parallel()
	for name, kw := range map[string]func(*store.Store) KeeperWork{
		"no keeper work":                 func(*store.Store) KeeperWork { return nil },
		"keeper work without the runner": func(s *store.Store) KeeperWork { return newFakeKeeperWork(s) },
		"keeper work that does not run it": func(s *store.Store) KeeperWork {
			return heldRunner{newFakeKeeperWork(s), false}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, g, a, b, c := rhwGoal(t)
			f := newFake(s)
			var got []string
			sch := &Scheduler{Store: s, MaxParallel: 2, MaxInFlight: 3, RunTask: f.run, Sleep: pollSleep, Out: &syncBuf{}}
			waitAll(t, runAll(context.Background(), sch, RunOptions{Goal: g, KeeperWork: kw(s), PollInterval: time.Millisecond,
				Options: Options{Reprepare: rtpReprepare(t, s, &got)}}))

			if !slices.Equal(got, []string{b}) {
				t.Errorf("re-prepared %v, want %s inline", got, b)
			}
			if tk := status(t, s, b); tk.Status != store.TaskPublished {
				t.Errorf("b = %s: %s, want published", tk.Status, tk.Reason)
			}
			q, err := s.KeeperWorkQueue(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(q) != 0 {
				t.Errorf("keeper work queued %+v, want none", q)
			}
			slices.Sort(f.seen)
			if want := []string{a + "=" + store.TaskPending, c + "=" + store.TaskPending}; !slices.Equal(f.seen, want) {
				t.Errorf("ran %v, want %v", f.seen, want)
			}
		})
	}
}
