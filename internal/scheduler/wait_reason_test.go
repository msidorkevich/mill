package scheduler

import (
	"context"
	"fmt"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

func swrReason(t *testing.T, s *store.Store, id string) string {
	t.Helper()
	tk, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk.WaitReason
}

// swrAwait polls until the task's wait reason is want, failing at once when end, the run
// that writes it, has ended first.
func swrAwait(t *testing.T, s *store.Store, id, want string, end testenv.End) {
	t.Helper()
	testenv.EventuallyUntil(t, fmt.Sprintf("wait reason of %s to be %q", id, want), func() bool {
		return swrReason(t, s, id) == want
	}, end)
}

// swrCountWrites makes the store's database log every non-empty wait reason written, and
// returns how many were written for a task so far.
func swrCountWrites(t *testing.T, s *store.Store) func(id string) int {
	t.Helper()
	for _, q := range []string{
		`CREATE TABLE swr_writes (id TEXT, reason TEXT)`,
		`CREATE TRIGGER swr_log AFTER UPDATE OF wait_reason ON tasks WHEN NEW.wait_reason <> ''
			BEGIN INSERT INTO swr_writes VALUES (NEW.id, NEW.wait_reason); END`,
	} {
		if _, err := s.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return func(id string) int {
		t.Helper()
		var n int
		if err := s.DB().QueryRow(`SELECT COUNT(*) FROM swr_writes WHERE id = ?`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
}

// swrEnd checks that the run ended with its goal done and that no task has a wait reason.
func swrEnd(t *testing.T, s *store.Store, ch chan runResult, ids ...string) {
	t.Helper()
	if r := wait(t, ch); r.err != nil || r.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v", r.res, r.err)
	}
	for _, id := range ids {
		if got := swrReason(t, s, id); got != "" {
			t.Errorf("wait reason of %s after the run = %q, want none", id, got)
		}
	}
}

func TestWaitReasonNamesOwnGlobAndRunningTask(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "b", owns: []string{"pkg/b/**"}}, task{id: "a", owns: []string{"pkg/a/**"}},
		task{id: "c", owns: []string{"other.go", "pkg/b/x.go", "pkg/a/x.go"}})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	f := newFake(s, a, b, c)
	writes := swrCountWrites(t, s)
	p := &ssSleeper{}
	// Two tasks are in flight, the limit: the overlap is named, not the limit. Limits makes
	// Run poll while it is full.
	lim := &liveCfgLimits{parallel: 2}
	sch := &Scheduler{Store: s, MaxParallel: 2, Limits: lim.get, RunTask: f.run, Sleep: p.sleep}
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})
	f.waitStartUntil(t, ended)
	f.waitStartUntil(t, ended)
	// c overlaps both running tasks; the first by id is named, at every poll.
	want := "waiting: shares pkg/a/x.go with " + a + " (running)"
	swrAwait(t, s, c, want, ended)
	p.ssAwaitWaits(t, 5, ended)
	if got := swrReason(t, s, c); got != want {
		t.Fatalf("wait reason = %q, want %q", got, want)
	}
	if n := writes(c); n != 1 {
		t.Fatalf("wait reason written %d times over several polls, want once", n)
	}
	f.release[a] <- store.TaskVerified
	swrAwait(t, s, c, "waiting: shares pkg/b/x.go with "+b+" (running)", ended)
	f.release[b] <- store.TaskVerified
	if id := f.waitStartUntil(t, ended); id != c {
		t.Fatalf("started %s, want %s", id, c)
	}
	if got := swrReason(t, s, c); got != "" {
		t.Fatalf("wait reason of the started task = %q, want none", got)
	}
	f.release[c] <- store.TaskVerified
	swrEnd(t, s, ch, a, b, c)
}

func TestWaitReasonNamesLiveMaxParallelWhenEverySlotIsHeld(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c"})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	f := newFake(s, a, b, c)
	lim := &liveCfgLimits{parallel: 1, in: 5}
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 5, Limits: lim.get, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})
	f.waitStartUntil(t, ended)
	swrAwait(t, s, b, "waiting for a free agent slot (max_parallel = 1)", ended)
	swrAwait(t, s, c, "waiting for a free agent slot (max_parallel = 1)", ended)
	lim.set(2, 5)
	if id := f.waitStartUntil(t, ended); id != b {
		t.Fatalf("started %s, want %s", id, b)
	}
	if got := swrReason(t, s, b); got != "" {
		t.Fatalf("wait reason of the started task = %q, want none", got)
	}
	swrAwait(t, s, c, "waiting for a free agent slot (max_parallel = 2)", ended)
	for _, id := range []string{a, b, c} {
		f.release[id] <- store.TaskVerified
	}
	swrEnd(t, s, ch, a, b, c)
}

func TestWaitReasonNamesLiveMaxInFlight(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c"})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	f := newFake(s, a, b, c)
	lim := &liveCfgLimits{parallel: 1, in: 1}
	sch := &Scheduler{Store: s, MaxParallel: 1, Limits: lim.get, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})
	f.waitStartUntil(t, ended)
	swrAwait(t, s, b, "waiting: max_in_flight = 1 tasks started", ended)
	lim.set(2, 2)
	f.waitStartUntil(t, ended)
	swrAwait(t, s, c, "waiting: max_in_flight = 2 tasks started", ended)
	for _, id := range []string{a, b, c} {
		f.release[id] <- store.TaskVerified
	}
	swrEnd(t, s, ch, a, b, c)
}

func TestWaitReasonIsRecordedAgainAfterItWasClearedElsewhere(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s, a)
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 2, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})
	f.waitStartUntil(t, ended)
	const want = "waiting for a free agent slot (max_parallel = 1)"
	swrAwait(t, s, b, want, ended)
	// A status change clears the stored reason without the run knowing.
	if err := s.SetTaskStatus(context.Background(), b, store.TaskPending, "", "touched"); err != nil {
		t.Fatal(err)
	}
	swrAwait(t, s, b, want, ended)
	f.release[a] <- store.TaskVerified
	swrEnd(t, s, ch, a, b)
}

func TestWaitReasonClearedWhenRunIsCancelled(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s, a, b)
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Sleep: pollSleep}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, ended := swsRunGoal(ctx, sch, g, Options{})
	f.waitStartUntil(t, ended)
	swrAwait(t, s, b, "waiting: max_in_flight = 1 tasks started", ended)
	cancel()
	if r := wait(t, ch); r.err != nil || r.res.Status != store.GoalBlocked {
		t.Fatalf("RunGoal = %+v, %v", r.res, r.err)
	}
	tk, err := s.GetTask(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskPending || tk.WaitReason != "" {
		t.Fatalf("task after the cancelled run: status %s, wait reason %q; want pending without one", tk.Status, tk.WaitReason)
	}
}

func TestWaitReasonClearedWhileLoadHoldStopsTheTask(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s, a)
	h := &lhHold{}
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 2, RunTask: f.run, Sleep: pollSleep, LoadHold: h.check}
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})
	f.waitStartUntil(t, ended)
	swrAwait(t, s, b, "waiting for a free agent slot (max_parallel = 1)", ended)
	h.set(true, nil)
	swrAwait(t, s, b, "", ended)
	h.set(false, nil)
	swrAwait(t, s, b, "waiting for a free agent slot (max_parallel = 1)", ended)
	f.release[a] <- store.TaskVerified
	swrEnd(t, s, ch, a, b)
}

func TestWaitReasonClearedWhenItsRunnerIsHeld(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s, a)
	slots := NewAgentSlots(1)
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 2, Slots: slots, RunTask: f.run, Sleep: pollSleep,
		NextRunner: func(context.Context, string) (string, error) { return "codex", nil }}
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})
	f.waitStartUntil(t, ended)
	swrAwait(t, s, b, "waiting for a free agent slot (max_parallel = 1)", ended)
	slots.a.pause("codex")
	swrAwait(t, s, b, "", ended)
	f.release[a] <- store.TaskVerified
	if r := wait(t, ch); r.err != nil {
		t.Fatal(r.err)
	}
}

func TestWaitReasonNamesAReopenedDependency(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "d"}, task{id: "a", owns: []string{"x.go"}},
		task{id: "b", owns: []string{"x.go"}, deps: []string{"d"}})
	a, b, d := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "d")
	f := newFake(s, a, d)
	sch := &Scheduler{Store: s, MaxParallel: 3, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})
	f.waitStartUntil(t, ended)
	f.waitStartUntil(t, ended)
	f.release[d] <- store.TaskVerified
	swrAwait(t, s, b, "waiting: shares x.go with "+a+" (running)", ended)
	if err := s.SetTaskStatus(context.Background(), d, store.TaskPending, "", "reopened"); err != nil {
		t.Fatal(err)
	}
	if id := f.waitStartUntil(t, ended); id != d {
		t.Fatalf("started %s, want %s", id, d)
	}
	swrAwait(t, s, b, "waiting for "+d+" to be published again", ended)
	f.release[d] <- store.TaskVerified
	f.release[a] <- store.TaskVerified
	swrEnd(t, s, ch, a, b, d)
}

// A slot released after a poll found none free for a task, such as while its wait reason is
// written, goes to that task, not to a later one the same poll looks at.
func TestWaitReasonTaskKeepsItsTurnWhenASlotIsReleasedDuringThePoll(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s, a, b)
	slots := NewAgentSlots(1)
	release, ok := slots.TryTake()
	if !ok {
		t.Fatal("no free agent slot in a new set")
	}
	// NextRunner is asked only while some runner is paused.
	slots.a.pause("codex")
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 2, Slots: slots, RunTask: f.run, Sleep: pollSleep,
		NextRunner: func(_ context.Context, id string) (string, error) {
			if id == b {
				release() // the poll has already skipped a
			}
			return "claude", nil
		}}
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})
	if id := f.waitStartUntil(t, ended); id != a {
		t.Errorf("started %s first, want %s", id, a)
	}
	f.release[a] <- store.TaskVerified
	f.release[b] <- store.TaskVerified
	swrEnd(t, s, ch, a, b)
}
