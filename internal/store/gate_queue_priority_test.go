package store

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// gateQueueHolder is a holder of task t<n> with the given priority.
func gateQueueHolder(n, priority int) GateHolder {
	h := gateSlotHolder(n)
	h.Priority = priority
	return h
}

// gateQueueAcquired is what a waiter started by gateQueueWait reports when
// AcquireGateSlot returns.
type gateQueueAcquired struct {
	taskID  string
	release func() error
	err     error
}

// gateQueueWait starts AcquireGateSlot for h with max one slot in a goroutine and returns
// once h is queued (onWait ran). The result is sent on got.
func gateQueueWait(t *testing.T, ctx context.Context, s *Store, h GateHolder, got chan<- gateQueueAcquired) {
	t.Helper()
	waiting := make(chan struct{})
	go func() {
		release, err := s.AcquireGateSlot(ctx, h, 1, gateSlotPoll, func() { close(waiting) })
		got <- gateQueueAcquired{taskID: h.TaskID, release: release, err: err}
	}()
	testenv.Receive(t, h.TaskID+" waiting for a gate slot", waiting)
}

// gateQueueNext receives the next acquire result and fails unless it is task want.
func gateQueueNext(t *testing.T, got <-chan gateQueueAcquired, want string) func() error {
	t.Helper()
	r := testenv.Receive(t, "the next gate slot acquire", got)
	if r.err != nil {
		t.Fatalf("AcquireGateSlot(%s): %v", r.taskID, r.err)
	}
	if r.taskID != want {
		t.Fatalf("gate slot went to %s, want %s", r.taskID, want)
	}
	return r.release
}

func gateQueueWaiters(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM gate_slot_waiters`).Scan(&n); err != nil {
		t.Fatalf("count gate slot waiters: %v", err)
	}
	return n
}

// gateQueueOrder holds the only slot, queues holders 2 and 3 with the given priorities in
// that order, releases the slot and checks the slot goes to the holder want first, then to
// the other one.
func gateQueueOrder(t *testing.T, p2, p3 int, first, second string) {
	path := gateSlotPath(t)
	s := gateSlotStore(t, path, nil)
	release := gateSlotAcquire(t, s, gateQueueHolder(1, 0), 1, nil)
	if n := gateQueueWaiters(t, s); n != 0 {
		t.Fatalf("after an immediate acquire: %d gate slot waiters, want 0", n)
	}

	got := make(chan gateQueueAcquired, 2)
	gateQueueWait(t, context.Background(), gateSlotStore(t, path, nil), gateQueueHolder(2, p2), got)
	gateQueueWait(t, context.Background(), gateSlotStore(t, path, nil), gateQueueHolder(3, p3), got)
	if n := gateQueueWaiters(t, s); n != 2 {
		t.Fatalf("with two holders waiting: %d gate slot waiters, want 2", n)
	}

	if err := release(); err != nil {
		t.Fatalf("release t1: %v", err)
	}
	releaseFirst := gateQueueNext(t, got, first)
	if n := gateSlotCount(t, s); n != 1 {
		t.Fatalf("after %s acquired: %d gate slots, want 1", first, n)
	}
	if err := releaseFirst(); err != nil {
		t.Fatalf("release %s: %v", first, err)
	}
	releaseSecond := gateQueueNext(t, got, second)
	if err := releaseSecond(); err != nil {
		t.Fatalf("release %s: %v", second, err)
	}
	if n := gateQueueWaiters(t, s); n != 0 {
		t.Errorf("after every acquire and release: %d gate slot waiters, want 0", n)
	}
	if n := gateSlotCount(t, s); n != 0 {
		t.Errorf("after every release: %d gate slots, want 0", n)
	}
}

func TestGateQueueHighestPriorityWaiterGetsTheFreedSlotFirst(t *testing.T) {
	// t2 (priority 1) starts waiting before t3 (priority 5); t3 still goes first.
	gateQueueOrder(t, 1, 5, "t3", "t2")
}

func TestGateQueueEqualPrioritiesAreServedInArrivalOrder(t *testing.T) {
	gateQueueOrder(t, 3, 3, "t2", "t3")
}

func TestGateQueueDeadWaiterDoesNotHoldBackOthers(t *testing.T) {
	path := gateSlotPath(t)
	dead := &sync.Map{}
	s := gateSlotStore(t, path, dead)
	release := gateSlotAcquire(t, s, gateQueueHolder(1, 0), 1, nil)

	// A waiter of a process that died while queued: its row stays behind, ranked first.
	deadPID := 1999
	dead.Store(deadPID, true)
	if _, err := s.DB().Exec(`INSERT INTO gate_slot_waiters (task_id, attempt, pid, executable, command, priority) VALUES (?, ?, ?, ?, ?, ?)`,
		"gone", 1, deadPID, "", "", 9); err != nil {
		t.Fatalf("insert dead waiter: %v", err)
	}

	got := make(chan gateQueueAcquired, 1)
	gateQueueWait(t, context.Background(), gateSlotStore(t, path, dead), gateQueueHolder(2, 1), got)
	if err := release(); err != nil {
		t.Fatalf("release t1: %v", err)
	}
	release2 := gateQueueNext(t, got, "t2")
	if n := gateQueueWaiters(t, s); n != 0 {
		t.Errorf("after t2 acquired: %d gate slot waiters, want 0 (the dead waiter is reclaimed)", n)
	}
	if err := release2(); err != nil {
		t.Fatalf("release t2: %v", err)
	}
}

func TestGateQueueCancelledWaiterLeavesNoRow(t *testing.T) {
	path := gateSlotPath(t)
	s := gateSlotStore(t, path, nil)
	release := gateSlotAcquire(t, s, gateQueueHolder(1, 0), 1, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan gateQueueAcquired, 1)
	gateQueueWait(t, ctx, gateSlotStore(t, path, nil), gateQueueHolder(2, 5), got)
	if n := gateQueueWaiters(t, s); n != 1 {
		t.Fatalf("while t2 waits: %d gate slot waiters, want 1", n)
	}
	cancel()
	r := testenv.Receive(t, "t2 to stop waiting", got)
	if !errors.Is(r.err, context.Canceled) {
		t.Fatalf("AcquireGateSlot(t2) after cancel: err = %v, want context.Canceled", r.err)
	}
	if n := gateQueueWaiters(t, s); n != 0 {
		t.Errorf("after t2 was cancelled: %d gate slot waiters, want 0", n)
	}

	// The cancelled waiter does not hold back a later, lower-priority one.
	got3 := make(chan gateQueueAcquired, 1)
	gateQueueWait(t, context.Background(), gateSlotStore(t, path, nil), gateQueueHolder(3, 1), got3)
	if err := release(); err != nil {
		t.Fatalf("release t1: %v", err)
	}
	release3 := gateQueueNext(t, got3, "t3")
	if err := release3(); err != nil {
		t.Fatalf("release t3: %v", err)
	}
	if n := gateQueueWaiters(t, s); n != 0 {
		t.Errorf("after every acquire and release: %d gate slot waiters, want 0", n)
	}
}
