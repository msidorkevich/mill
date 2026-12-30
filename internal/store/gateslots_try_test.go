package store

import (
	"context"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

func gateSlotTry(t *testing.T, s *Store, h GateHolder, max int) (func() error, bool) {
	t.Helper()
	release, ok, err := s.TryGateSlot(context.Background(), h, max)
	if err != nil {
		t.Fatalf("TryGateSlot(%s): %v", h.TaskID, err)
	}
	if ok && release == nil {
		t.Fatalf("TryGateSlot(%s) returned ok without a release func", h.TaskID)
	}
	return release, ok
}

// gateSlotStartWaiter starts AcquireGateSlot for h with max in the background and returns
// once it waits in the queue. The returned stop cancels it and waits for it to return.
func gateSlotStartWaiter(t *testing.T, s *Store, h GateHolder, max int) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	waiting := make(chan struct{})
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		release, err := s.AcquireGateSlot(ctx, h, max, gateSlotPoll, func() { close(waiting) })
		if err == nil {
			t.Errorf("waiter %s got a slot; the test expects it to keep waiting", h.TaskID)
			if rerr := release(); rerr != nil {
				t.Errorf("release waiter's slot: %v", rerr)
			}
		}
	}()
	testenv.ReceiveUntil(t, "AcquireGateSlot of "+h.TaskID+" to wait", waiting, testenv.End{What: "AcquireGateSlot of " + h.TaskID + " returned", C: ended})
	return func() {
		cancel()
		testenv.Receive(t, "AcquireGateSlot of "+h.TaskID+" to return after cancel", ended)
	}
}

func TestTryGateSlotFailsWithoutQueueingWhenAllSlotsHeld(t *testing.T) {
	s := gateSlotStore(t, gateSlotPath(t), nil)
	r1 := gateSlotAcquire(t, s, gateSlotHolder(1), 2, nil)
	r2 := gateSlotAcquire(t, s, gateSlotHolder(2), 2, nil)
	if _, ok := gateSlotTry(t, s, gateSlotHolder(3), 2); ok {
		t.Fatal("TryGateSlot took a slot with both slots held")
	}
	if n := gateSlotWaiterCount(t, s); n != 0 {
		t.Fatalf("gate slot waiters after TryGateSlot = %d, want 0", n)
	}
	if n := gateSlotCount(t, s); n != 2 {
		t.Fatalf("gate slots = %d, want 2", n)
	}
	for _, r := range []func() error{r1, r2} {
		if err := r(); err != nil {
			t.Fatalf("release: %v", err)
		}
	}
}

func TestTryGateSlotTakesFreeSlotThatOtherStoresCount(t *testing.T) {
	path := gateSlotPath(t)
	s1 := gateSlotStore(t, path, nil)
	s2 := gateSlotStore(t, path, nil)
	release, ok := gateSlotTry(t, s1, gateSlotHolder(1), 1)
	if !ok {
		t.Fatal("TryGateSlot did not take the free slot")
	}
	if n := gateSlotWaiterCount(t, s1); n != 0 {
		t.Fatalf("gate slot waiters after TryGateSlot = %d, want 0", n)
	}
	if _, ok := gateSlotTry(t, s2, gateSlotHolder(2), 1); ok {
		t.Fatal("second store's TryGateSlot took a slot the first store holds")
	}

	waiting := make(chan struct{})
	type result struct {
		release func() error
		err     error
	}
	done := make(chan result, 1)
	go func() {
		r, err := s2.AcquireGateSlot(context.Background(), gateSlotHolder(3), 1, gateSlotPoll, func() { close(waiting) })
		done <- result{r, err}
	}()
	testenv.Eventually(t, "the other store's acquirer to wait or return", func() bool {
		select {
		case <-waiting:
			return true
		case r := <-done:
			t.Fatalf("AcquireGateSlot in another store got a slot while TryGateSlot held it (err %v)", r.err)
		default:
		}
		return false
	})
	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	r := testenv.Receive(t, "the other store's slot after release", done)
	if r.err != nil {
		t.Fatalf("AcquireGateSlot: %v", r.err)
	}
	if err := r.release(); err != nil {
		t.Fatalf("release: %v", err)
	}
}

func TestTryGateSlotYieldsToOlderWaiterOfEqualPriority(t *testing.T) {
	path := gateSlotPath(t)
	s1 := gateSlotStore(t, path, nil)
	s2 := gateSlotStore(t, path, nil)
	held := gateSlotAcquire(t, s1, gateSlotHolder(1), 1, nil)
	// The waiter polls with max 1, so it keeps waiting while TryGateSlot sees a free slot
	// out of 2.
	stop := gateSlotStartWaiter(t, s2, gateSlotHolder(2), 1)
	defer stop()

	if _, ok := gateSlotTry(t, s1, gateSlotHolder(3), 2); ok {
		t.Fatal("TryGateSlot took a free slot ahead of an older waiter of equal priority")
	}
	if n := gateSlotCount(t, s1); n != 1 {
		t.Fatalf("gate slots = %d, want 1", n)
	}

	// A holder of higher priority ranks ahead of the waiter and takes the free slot.
	high := gateSlotHolder(4)
	high.Priority = 1
	release, ok := gateSlotTry(t, s1, high, 2)
	if !ok {
		t.Fatal("TryGateSlot of higher priority did not take the free slot")
	}
	// Stop the waiter before releasing: once no slot is held it would take one. stop is
	// safe to call again from the defer.
	stop()
	for _, r := range []func() error{release, held} {
		if err := r(); err != nil {
			t.Fatalf("release: %v", err)
		}
	}
}

func TestTryGateSlotReclaimsSlotOfDeadProcess(t *testing.T) {
	dead := &sync.Map{}
	s := gateSlotStore(t, gateSlotPath(t), dead)
	gateSlotAcquire(t, s, gateSlotHolder(1), 1, nil) // never released: its process dies
	if _, ok := gateSlotTry(t, s, gateSlotHolder(2), 1); ok {
		t.Fatal("TryGateSlot took the slot of a live holder")
	}
	dead.Store(gateSlotHolder(1).PID, true)
	release, ok := gateSlotTry(t, s, gateSlotHolder(2), 1)
	if !ok {
		t.Fatal("TryGateSlot did not reclaim the slot of a dead process")
	}
	if n := gateSlotCount(t, s); n != 1 {
		t.Fatalf("gate slots after reclaim = %d, want 1", n)
	}
	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}
}

func TestTryGateSlotReleaseTwiceFreesOneSlot(t *testing.T) {
	s := gateSlotStore(t, gateSlotPath(t), nil)
	release, ok := gateSlotTry(t, s, gateSlotHolder(1), 2)
	if !ok {
		t.Fatal("TryGateSlot did not take a free slot")
	}
	other := gateSlotAcquire(t, s, gateSlotHolder(2), 2, func() { t.Error("acquirer waited with a free slot") })
	if err := release(); err != nil {
		t.Fatalf("first release: %v", err)
	}
	if err := release(); err != nil {
		t.Fatalf("second release: %v", err)
	}
	if n := gateSlotCount(t, s); n != 1 {
		t.Fatalf("gate slots after releasing one twice = %d, want 1 (the other holder's)", n)
	}
	if err := other(); err != nil {
		t.Fatalf("release other: %v", err)
	}
}
