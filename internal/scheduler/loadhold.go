package scheduler

import (
	"context"
	"sync"
	"time"
)

// Lines printed when the load hold begins and ends.
const (
	loadHoldBegins = "waiting for load: a gate waits for the machine load; starting no agent"
	loadHoldEnds   = "load wait over: no gate waits for the machine load; starting agents again"
)

// loadHold remembers whether the run's starts are held by Scheduler.LoadHold, so the hold's
// beginning and end, and each new error, are printed once.
type loadHold struct {
	mu      sync.Mutex
	held    bool
	lastErr string
}

// loadHeld asks LoadHold whether a gate waits for the machine load, so no agent may start.
// An error is printed (once while it repeats) and holds the start. Without LoadHold nothing
// is held.
func (s *Scheduler) loadHeld(ctx context.Context, h *loadHold) bool {
	if s.LoadHold == nil {
		return false
	}
	held, err := s.LoadHold(ctx)
	h.mu.Lock()
	defer h.mu.Unlock()
	if err != nil {
		held = true
		if msg := err.Error(); msg != h.lastErr {
			h.lastErr = msg
			s.logf("load hold: %v; starting no agent until it can be checked", err)
		}
	} else {
		h.lastErr = ""
	}
	if held != h.held {
		h.held = held
		if held {
			s.logf("%s", loadHoldBegins)
		} else {
			s.logf("%s", loadHoldEnds)
		}
	}
	return held
}

// waitLoadHold returns once loadHeld reports no hold, asking again every d, or with ctx's
// error when ctx ends first. It waits on its own timer, not on Sleep, as running tasks call it
// while the run loop sleeps.
func (s *Scheduler) waitLoadHold(ctx context.Context, h *loadHold, d time.Duration) error {
	for s.loadHeld(ctx, h) {
		t := time.NewTimer(d)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
	}
	return ctx.Err()
}
