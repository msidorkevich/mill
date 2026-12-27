package scheduler

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// trackingKeeperWork is a fakeKeeperWork that is also a KeeperWorkTracker: it claims items
// unstarted and records their waiting notes and starts in the store, by its injected clock.
type trackingKeeperWork struct {
	*fakeKeeperWork
	mu  sync.Mutex
	now time.Time
}

func newTrackingKeeperWork(s *store.Store) *trackingKeeperWork {
	return &trackingKeeperWork{fakeKeeperWork: newFakeKeeperWork(s), now: kwAt}
}

func (k *trackingKeeperWork) setNow(at time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.now = at
}

func (k *trackingKeeperWork) clock() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.now
}

func (k *trackingKeeperWork) ClaimPending(ctx context.Context) (store.KeeperWork, bool, error) {
	return k.s.ClaimKeeperWorkPending(ctx, k.claimer, k.clock())
}

func (k *trackingKeeperWork) Waiting(ctx context.Context, w store.KeeperWork, note string) error {
	return k.s.SetKeeperWorkWaiting(ctx, w.ID, k.claimer.Owner, note)
}

func (k *trackingKeeperWork) Start(ctx context.Context, w store.KeeperWork) error {
	return k.s.StartKeeperWork(ctx, w.ID, k.claimer.Owner, k.clock())
}

// kwwActive returns keeper work id as the store's queue lists it; ok is false when it is
// neither queued nor running.
func kwwActive(t *testing.T, s *store.Store, id int64) (store.KeeperWork, bool) {
	t.Helper()
	ws, err := s.KeeperWorkQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range ws {
		if w.ID == id {
			return w, true
		}
	}
	return store.KeeperWork{}, false
}

// kwwAwaitNote waits until item id is running unstarted with the waiting note want. It fails
// at once when end ends first.
func kwwAwaitNote(t *testing.T, s *store.Store, id int64, want string, end testenv.End) {
	t.Helper()
	testenv.EventuallyUntil(t, "keeper work to wait with note "+want, func() bool {
		w, ok := kwwActive(t, s, id)
		return ok && w.Waiting == want
	}, end)
	w, _ := kwwActive(t, s, id)
	if w.State != store.KeeperWorkRunning || w.ClaimedAt.IsZero() || !w.StartedAt.IsZero() {
		t.Fatalf("waiting keeper work = %+v, want running, claimed and not started", w)
	}
}

// kwwStarted asserts that the started item w is recorded started at at with no waiting note.
func kwwStarted(t *testing.T, s *store.Store, w store.KeeperWork, at time.Time) {
	t.Helper()
	got, ok := kwwActive(t, s, w.ID)
	if !ok || !got.StartedAt.Equal(at) || got.Waiting != "" {
		t.Fatalf("started keeper work = %+v (listed %v), want started at %s with no waiting note", got, ok, at)
	}
}

// kwwVerify sets task id running and then verified.
func kwwVerify(t *testing.T, s *store.Store, id string) {
	t.Helper()
	for _, st := range []string{store.TaskRunning, store.TaskVerified} {
		if err := s.SetTaskStatus(context.Background(), id, st, "", ""); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSchedulerKeeperWorkWaitingNoteNamesTheSlotHoldersAndStartTimeCountsFromItsStart(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "k"}, task{id: "k2"}, task{id: "a"})
	k, k2, a := store.TaskID(g, "k"), store.TaskID(g, "k2"), store.TaskID(g, "a")
	kwwVerify(t, s, k)
	kwwVerify(t, s, k2)
	f := newFake(s, a)
	kw := newTrackingKeeperWork(s)
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 3, RunTask: f.run, Sleep: pollSleep}
	ch := make(chan runAllResult, 1)
	runEnded := make(chan struct{})
	ended := testenv.End{What: "Scheduler.Run returned", C: runEnded}
	go func() {
		r, err := sch.Run(context.Background(), RunOptions{Goal: g, KeeperWork: kw})
		ch <- runAllResult{r, err}
		close(runEnded)
	}()
	if got := f.waitStartUntil(t, ended); got != a {
		t.Fatalf("started %s, want %s", got, a)
	}

	// a holds the only agent slot: both ci-fix items are claimed and wait, naming a.
	first := kwQueue(t, s, store.KeeperWorkCIFix, k)
	kwwAwaitNote(t, s, first, "waiting for an agent slot: held by "+a, ended)
	second := kwQueue(t, s, store.KeeperWorkCIFix, k2)
	kwwAwaitNote(t, s, second, "waiting for an agent slot: held by "+a, ended)

	// a ends: the first item takes its slot and starts by the clock of that moment.
	firstAt := kwAt.Add(time.Hour)
	kw.setNow(firstAt)
	f.release[a] <- store.TaskVerified
	if got := kw.waitStart(t); got.ID != first {
		t.Fatalf("started keeper work %d, want %d", got.ID, first)
	}
	kwwStarted(t, s, store.KeeperWork{ID: first}, firstAt)
	// The second item now waits on the first one.
	kwwAwaitNote(t, s, second, "waiting for an agent slot: held by keeper ci-fix on "+k, ended)

	secondAt := kwAt.Add(2 * time.Hour)
	kw.setNow(secondAt)
	kw.release <- nil
	if got := kw.waitStart(t); got.ID != second {
		t.Fatalf("started keeper work %d, want %d", got.ID, second)
	}
	kwwStarted(t, s, store.KeeperWork{ID: second}, secondAt)
	kw.release <- nil
	waitAll(t, ch)
	for _, id := range []int64{first, second} {
		if got := kwItem(t, s, id); got.State != store.KeeperWorkDone {
			t.Fatalf("keeper work %d = %s, want done", id, got.State)
		}
	}
}

func TestSchedulerKeeperWorkWithAFreeSlotStartsAtOnceWithoutAWaitingNote(t *testing.T) {
	t.Parallel()
	s, g, _, id := kwGoal(t, store.KeeperWorkCIFix)
	kw := newTrackingKeeperWork(s)
	startAt := kwAt.Add(30 * time.Minute)
	kw.setNow(startAt)
	logs := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: newFake(s).run, Sleep: pollSleep, Out: logs}
	ch := make(chan runAllResult, 1)
	go func() {
		r, err := sch.Run(context.Background(), RunOptions{Goal: g, KeeperWork: kw})
		ch <- runAllResult{r, err}
	}()

	if got := kw.waitStart(t); got.ID != id {
		t.Fatalf("started keeper work %d, want %d", got.ID, id)
	}
	kwwStarted(t, s, store.KeeperWork{ID: id}, startAt)
	kw.release <- nil
	waitAll(t, ch)
	if strings.Contains(logs.String(), "waits for a free agent slot") {
		t.Fatalf("the item waited for a slot that was free; log:\n%s", logs.String())
	}
	if got := kwItem(t, s, id); got.State != store.KeeperWorkDone {
		t.Fatalf("keeper work = %s, want done", got.State)
	}
}

// kwwHeldRunner runs a goal of tasks a, b and c with MaxParallel 2 and MaxInFlight 2: a's run
// ends with outcome aOut or, when aOut is nil, rate limited, while b runs until released. The
// scheduler looks up c's runner (NextRunner) only once a's end holds a runner; a ci-fix item
// queued on k after that waits with note want, never starts and ends queued with the run.
func kwwHeldRunner(t *testing.T, aOut *pipeline.Outcome, want string) runAllResult {
	t.Helper()
	s, g := newGoal(t, task{id: "k"}, task{id: "a"}, task{id: "b"}, task{id: "c"})
	k, a, b := store.TaskID(g, "k"), store.TaskID(g, "a"), store.TaskID(g, "b")
	kwwVerify(t, s, k)
	f := newFake(s, b)
	if aOut == nil {
		f.limits[a] = time.Time{}
	}
	// a reports its start and then ends only once the test has received b's start too: an
	// auth-expired end stops Run from starting more tasks, so if it came first, b would never
	// start.
	aMayEnd := make(chan struct{})
	awaitAMayEnd := func(ctx context.Context) error {
		select {
		case <-aMayEnd:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	run := func(ctx context.Context, id string) (pipeline.Outcome, error) {
		if id != a {
			return f.run(ctx, id)
		}
		if aOut != nil {
			f.started <- id
			if err := awaitAMayEnd(ctx); err != nil {
				return pipeline.Outcome{}, err
			}
			return *aOut, nil
		}
		// The fake records the rate-limited end of a in the store, but Run sees it only once
		// b's start is proven.
		out, err := f.run(ctx, id)
		if werr := awaitAMayEnd(ctx); werr != nil {
			return pipeline.Outcome{}, werr
		}
		return out, err
	}
	held := make(chan struct{})
	var once sync.Once
	next := func(ctx context.Context, id string) (string, error) {
		once.Do(func() { close(held) })
		return "fake", nil
	}
	kw := newTrackingKeeperWork(s)
	sch := &Scheduler{Store: s, MaxParallel: 2, MaxInFlight: 2, RunTask: run, NextRunner: next, Sleep: pollSleep}
	// A failed wait ends the test with a still waiting for aMayEnd: cancel Run then.
	runCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch := make(chan runAllResult, 1)
	runEnded := make(chan struct{})
	ended := testenv.End{What: "Scheduler.Run returned", C: runEnded}
	go func() {
		r, err := sch.Run(runCtx, RunOptions{Goal: g, KeeperWork: kw})
		ch <- runAllResult{r, err}
		close(runEnded)
	}()
	got := []string{f.waitStartUntil(t, ended), f.waitStartUntil(t, ended)}
	if !slices.Contains(got, a) || !slices.Contains(got, b) {
		t.Fatalf("started %v, want %s and %s", got, a, b)
	}
	close(aMayEnd)
	testenv.ReceiveUntil(t, "a's end to hold a runner", held, ended)

	id := kwQueue(t, s, store.KeeperWorkCIFix, k)
	kwwAwaitNote(t, s, id, want, ended)
	f.release[b] <- store.TaskVerified
	r := testenv.ReceiveUntil(t, "the end of Run", ch, ended)
	select {
	case w := <-kw.started:
		t.Fatalf("keeper work %d ran while its runner was held", w.ID)
	default:
	}
	if w, ok := kwwActive(t, s, id); !ok || w.State != store.KeeperWorkQueued || w.Waiting != "" {
		t.Fatalf("keeper work = %+v after the run, want queued with no waiting note", w)
	}
	return r
}

func TestSchedulerKeeperWorkWaitingNoteNamesARateLimitedRunner(t *testing.T) {
	t.Parallel()
	r := kwwHeldRunner(t, nil, "waiting for an agent slot: every runner rate limited")
	if r.err != nil {
		t.Fatalf("Run: %v", r.err)
	}
}

func TestSchedulerKeeperWorkWaitingNoteNamesALoggedOutRunner(t *testing.T) {
	t.Parallel()
	r := kwwHeldRunner(t, &pipeline.Outcome{AuthExpired: true, AuthRunner: "fake"}, "waiting for an agent slot: runner fake logged out")
	var ae *AuthError
	if !errors.As(r.err, &ae) {
		t.Fatalf("Run = %v, want an AuthError", r.err)
	}
}
