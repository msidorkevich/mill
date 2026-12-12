package gate

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// slotWithStore opens a store on a temporary path; every slot holder counts as alive.
func slotWithStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"), store.Options{
		ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return s
}

// slotWithFree reports whether the single gate slot is free, without waiting for one.
func slotWithFree(t *testing.T, s *store.Store) bool {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release, err := s.AcquireGateSlot(ctx, store.GateHolder{TaskID: "g1/probe", Attempt: 1}, 1, time.Millisecond, cancel)
	if err != nil {
		if ctx.Err() != nil {
			return false
		}
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	return true
}

func slotWithSlot(s *store.Store, task string) *Slot {
	return &Slot{Store: s, Holder: store.GateHolder{TaskID: task, Attempt: 1}, Max: 1, Poll: time.Millisecond}
}

func TestSlotWithHoldsSlotWhileFunctionRuns(t *testing.T) {
	s := slotWithStore(t)
	ran, heldInside := false, false
	err := WithSlot(context.Background(), slotWithSlot(s, "g1/task"), nil, func(context.Context) error {
		ran = true
		heldInside = !slotWithFree(t, s)
		return nil
	})
	if err != nil {
		t.Fatalf("WithSlot: %v", err)
	}
	if !ran || !heldInside {
		t.Fatalf("ran = %v, slot held while running = %v; want both true", ran, heldInside)
	}
	if !slotWithFree(t, s) {
		t.Fatal("the slot is still held after WithSlot returned")
	}
}

func TestSlotWithReleasesSlotOnError(t *testing.T) {
	s := slotWithStore(t)
	boom := errors.New("boom")
	err := WithSlot(context.Background(), slotWithSlot(s, "g1/task"), nil, func(context.Context) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("WithSlot returned %v, want the function's error", err)
	}
	if !slotWithFree(t, s) {
		t.Fatal("the slot is still held after the function failed")
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the panic of the function did not reach the caller")
			}
		}()
		_ = WithSlot(context.Background(), slotWithSlot(s, "g1/task"), nil, func(context.Context) error { panic("boom") })
	}()
	if !slotWithFree(t, s) {
		t.Fatal("the slot is still held after the function panicked")
	}
}

func TestSlotWithReturnsWhenCancelledWhileWaiting(t *testing.T) {
	s := slotWithStore(t)
	release, err := s.AcquireGateSlot(context.Background(), store.GateHolder{TaskID: "g1/other", Attempt: 1}, 1, time.Millisecond, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sl := slotWithSlot(s, "g1/task")
	waited := false
	sl.OnWait = func() {
		waited = true
		cancel()
	}
	ran := false
	err = WithSlot(ctx, sl, nil, func(context.Context) error {
		ran = true
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("WithSlot returned %v, want an error wrapping context.Canceled", err)
	}
	if !waited || ran {
		t.Fatalf("waited = %v, ran = %v; want a wait and no run", waited, ran)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if !slotWithFree(t, s) {
		t.Fatal("a cancelled WithSlot took a slot")
	}
}
