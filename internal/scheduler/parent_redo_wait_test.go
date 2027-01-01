package scheduler

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// prwRun is a run of child c, which depends on p and q. While q runs, c cannot start and the
// run goes on.
type prwRun struct {
	s       *store.Store
	p, q, c string
	f       *fake
	sleeps  *ssSleeper
	ch      chan runResult
	ended   testenv.End
}

// prwStart starts the run and returns once p and q are running.
func prwStart(t *testing.T) *prwRun {
	t.Helper()
	s, g := newGoal(t, task{id: "p"}, task{id: "q"}, task{id: "c", deps: []string{"p", "q"}})
	r := &prwRun{s: s, p: store.TaskID(g, "p"), q: store.TaskID(g, "q"), c: store.TaskID(g, "c"), sleeps: &ssSleeper{}}
	r.f = newFake(s, r.p, r.q, r.c)
	// Live limits make the run poll also while it is full.
	lim := &liveCfgLimits{parallel: 2}
	sch := &Scheduler{Store: s, MaxParallel: 2, Limits: lim.get, RunTask: r.f.run, Sleep: r.sleeps.sleep}
	r.ch, r.ended = swsRunGoal(context.Background(), sch, g, Options{})
	r.f.waitStartUntil(t, r.ended)
	r.f.waitStartUntil(t, r.ended)
	return r
}

func (r *prwRun) prwPolls(t *testing.T) {
	t.Helper()
	r.sleeps.ssAwaitWaits(t, 5, r.ended)
}

// prwFinish ends the running attempt of task id in status and waits until it is stored.
func (r *prwRun) prwFinish(t *testing.T, id, status string) {
	t.Helper()
	r.f.release[id] <- status
	testenv.EventuallyUntil(t, id+" to be "+status, func() bool {
		tk, err := r.s.GetTask(context.Background(), id)
		return err == nil && tk.Status == status
	}, r.ended)
}

// prwRedo puts the done parent back to pending and waits for its new attempt to start.
func (r *prwRun) prwRedo(t *testing.T) {
	t.Helper()
	if err := r.s.SetTaskStatus(context.Background(), r.p, store.TaskPending, "", "reopened"); err != nil {
		t.Fatal(err)
	}
	r.prwStarts(t, r.p)
}

func (r *prwRun) prwStarts(t *testing.T, id string) {
	t.Helper()
	if got := r.f.waitStartUntil(t, r.ended); got != id {
		t.Fatalf("started %s, want %s", got, id)
	}
}

// prwWant checks the child's status and wait reason.
func (r *prwRun) prwWant(t *testing.T, status, reason string) {
	t.Helper()
	tk, err := r.s.GetTask(context.Background(), r.c)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != status || tk.WaitReason != reason {
		t.Fatalf("child: status %s, wait reason %q; want %s, %q", tk.Status, tk.WaitReason, status, reason)
	}
}

func (r *prwRun) prwReason() string { return "waiting for " + r.p + " to be published again" }

func TestParentRedoIsNamedUntilTheChildStarts(t *testing.T) {
	t.Parallel()
	for _, done := range []string{store.TaskVerified, store.TaskPublished} {
		t.Run(done, func(t *testing.T) {
			t.Parallel()
			r := prwStart(t)
			r.prwFinish(t, r.p, store.TaskVerified)
			if done != store.TaskVerified {
				if err := r.s.SetTaskStatus(context.Background(), r.p, done, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			r.prwPolls(t)
			r.prwWant(t, store.TaskPending, "")

			r.prwRedo(t)
			swrAwait(t, r.s, r.c, r.prwReason(), r.ended)
			r.prwPolls(t)
			r.prwWant(t, store.TaskPending, r.prwReason())

			// q has never been done: with p done again, nothing is named.
			r.prwFinish(t, r.p, store.TaskVerified)
			swrAwait(t, r.s, r.c, "", r.ended)
			r.f.release[r.q] <- store.TaskVerified
			r.prwStarts(t, r.c)
			r.prwWant(t, store.TaskRunning, "")
			r.f.release[r.c] <- store.TaskVerified
			swrEnd(t, r.s, r.ch, r.p, r.q, r.c)
		})
	}
}

func TestParentRedoIsNotNamedForAParentNeverDone(t *testing.T) {
	t.Parallel()
	r := prwStart(t)
	r.prwPolls(t)
	r.prwWant(t, store.TaskPending, "")
	r.f.release[r.p] <- store.TaskVerified
	r.f.release[r.q] <- store.TaskVerified
	r.prwStarts(t, r.c)
	r.f.release[r.c] <- store.TaskVerified
	swrEnd(t, r.s, r.ch, r.p, r.q, r.c)
}

func TestParentRedoStaysNamedWithoutReadingEventsAgain(t *testing.T) {
	t.Parallel()
	r := prwStart(t)
	r.prwFinish(t, r.p, store.TaskVerified)
	r.prwRedo(t)
	swrAwait(t, r.s, r.c, r.prwReason(), r.ended)
	// A later read of the parent's events would find that it was never done.
	for _, q := range []string{`DROP TRIGGER events_no_delete`, `DELETE FROM events`} {
		if _, err := r.s.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	r.prwPolls(t)
	r.prwWant(t, store.TaskPending, r.prwReason())

	// A parent that ends blocked is still the one waited for.
	r.prwFinish(t, r.p, store.TaskBlocked)
	r.prwPolls(t)
	r.prwWant(t, store.TaskPending, r.prwReason())

	// The run's end clears the reason.
	r.f.release[r.q] <- store.TaskVerified
	if res := wait(t, r.ch); res.err != nil || res.res.Status != store.GoalBlocked {
		t.Fatalf("RunGoal = %+v, %v", res.res, res.err)
	}
	r.prwWant(t, store.TaskPending, "")
}
