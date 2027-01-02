package scheduler

import (
	"context"
)

// Lines printed when the load hold begins and ends.
const (
	loadHoldBegins = "waiting for load: a gate waits for the machine load; starting no agent"
	loadHoldEnds   = "load wait over: no gate waits for the machine load; starting agents again"
)

// loadHold remembers whether the run's starts are held by Scheduler.LoadHold, so the hold's
// beginning and end, and each new error, are printed once.
type loadHold struct {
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
