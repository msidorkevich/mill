package store

import (
	"context"
	"time"
)

// SetCommandStep records step as what the command id, running for holder, is doing since at;
// "" clears the step and its start time. An unknown command, one of another repository, or
// one not running for holder is an error.
func (s *Store) SetCommandStep(ctx context.Context, id int64, holder, step string, at time.Time) error {
	var since any // NULL when there is no step
	if step != "" {
		since = at.UTC().Format(timeLayout)
	}
	return s.updateOwnedCommand(ctx, "set the step of", id, holder, `step = ?, step_since = ?`, step, since)
}
