package scheduler

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// trackingCommand is a fakeCommand that is also a CommandTracker: it claims items
// unstarted and records their waiting notes and starts in the store, by its injected clock.
type trackingCommand struct {
	*fakeCommand
	mu  sync.Mutex
	now time.Time
}

func newTrackingCommand(s *store.Store) *trackingCommand {
	return &trackingCommand{fakeCommand: newFakeCommand(s), now: kwAt}
}

func (k *trackingCommand) setNow(at time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.now = at
}

func (k *trackingCommand) clock() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.now
}

func (k *trackingCommand) ClaimPending(ctx context.Context) (store.Command, bool, error) {
	return k.s.ClaimCommandPending(ctx, k.claimer, k.clock())
}

func (k *trackingCommand) Waiting(ctx context.Context, w store.Command, note string) error {
	return k.s.SetCommandWaiting(ctx, w.ID, k.claimer.Owner, note)
}

func (k *trackingCommand) Start(ctx context.Context, w store.Command) error {
	return k.s.StartCommand(ctx, w.ID, k.claimer.Owner, k.clock())
}

// kwwActive returns keeper work id as the store's queue lists it; ok is false when it is
// neither queued nor running.
func kwwActive(t *testing.T, s *store.Store, id int64) (store.Command, bool) {
	t.Helper()
	ws, err := s.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range ws {
		if w.ID == id {
			return w, true
		}
	}
	return store.Command{}, false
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
	if w.State != store.CommandRunning || w.ClaimedAt.IsZero() || !w.StartedAt.IsZero() {
		t.Fatalf("waiting keeper work = %+v, want running, claimed and not started", w)
	}
}

// kwwStarted asserts that the started item w is recorded started at at with no waiting note.
func kwwStarted(t *testing.T, s *store.Store, w store.Command, at time.Time) {
	t.Helper()
	got, ok := kwwActive(t, s, w.ID)
	if !ok || !got.StartedAt.Equal(at) || got.Waiting != "" {
		t.Fatalf("started keeper work = %+v (listed %v), want started at %s with no waiting note", got, ok, at)
	}
}

func TestSchedulerCommandWaitingNoteNamesTheGateSlotsAndStartTimeCountsFromItsStart(t *testing.T) {
	t.Parallel()
	s, g, _, id := kwGoal(t, store.CommandGate, task{id: "h"})
	h := store.TaskID(g, "h")
	rels := exqHoldGateSlots(t, s, 1)
	f := newFake(s, h) // h keeps the run going while the gate command waits
	kw := newTrackingCommand(s)
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 3, MaxParallelGates: 1, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunAll(context.Background(), sch, RunOptions{Goal: g, Commands: kw})
	kwwAwaitNote(t, s, id, "waiting for a gate slot: all 1 are held", ended)

	startAt := kwAt.Add(time.Hour)
	kw.setNow(startAt)
	if err := rels[0](); err != nil {
		t.Fatal(err)
	}
	if got := kw.swsWaitStart(t, ended); got.ID != id {
		t.Fatalf("started keeper work %d, want %d", got.ID, id)
	}
	kwwStarted(t, s, store.Command{ID: id}, startAt)
	kw.release <- nil
	f.release[h] <- store.TaskVerified
	waitAll(t, ch)
	if got := kwItem(t, s, id); got.State != store.CommandDone {
		t.Fatalf("keeper work = %s, want done", got.State)
	}
}

func TestSchedulerCommandWithRoomStartsAtOnceWithoutAWaitingNote(t *testing.T) {
	t.Parallel()
	s, g, _, id := kwGoal(t, store.CommandCIFix)
	kw := newTrackingCommand(s)
	startAt := kwAt.Add(30 * time.Minute)
	kw.setNow(startAt)
	logs := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: newFake(s).run, Sleep: pollSleep, Out: logs}
	ch, ended := swsRunAll(context.Background(), sch, RunOptions{Goal: g, Commands: kw})

	if got := kw.swsWaitStart(t, ended); got.ID != id {
		t.Fatalf("started keeper work %d, want %d", got.ID, id)
	}
	kwwStarted(t, s, store.Command{ID: id}, startAt)
	kw.release <- nil
	waitAll(t, ch)
	if strings.Contains(logs.String(), " waits for ") {
		t.Fatalf("the item waited though there was room; log:\n%s", logs.String())
	}
	if got := kwItem(t, s, id); got.State != store.CommandDone {
		t.Fatalf("keeper work = %s, want done", got.State)
	}
}
