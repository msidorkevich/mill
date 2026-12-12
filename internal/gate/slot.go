package gate

import (
	"context"
	"errors"
	"fmt"
)

// WithSlot runs fn while it holds one of the gate slots of s, after waiting, inside the slot,
// for the load of load to drop to its Max (load may be nil). It waits like Check: it queues for
// a free slot, calls s.OnWait once when every slot is held, records the slot's host row, then
// waits for the load. A ctx done while waiting returns an error wrapping ctx.Err() without
// calling fn; a slot already taken is released. The slot is released when fn returns, fails
// or panics; a release error is joined to fn's error.
func WithSlot(ctx context.Context, s *Slot, load *LoadWait, fn func(context.Context) error) error {
	if s == nil {
		return errors.New("gate slot: no slot to hold")
	}
	_, err := hold(ctx, s, load, fn)
	return err
}

// hold is WithSlot for Check: s may be nil (then only the load wait runs), and interrupted
// reports that ctx was done while waiting for the slot or the load, so fn did not run.
func hold(ctx context.Context, s *Slot, load *LoadWait, fn func(context.Context) error) (interrupted bool, err error) {
	if s != nil {
		release, err := s.Store.AcquireGateSlot(ctx, s.Holder, s.Max, s.Poll, s.OnWait)
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				// Interrupted while waiting: no slot was taken.
				interrupted = true
				if !errors.Is(err, cerr) {
					err = fmt.Errorf("%w: %w", err, cerr)
				}
			}
			return interrupted, err
		}
		defer func() {
			if rerr := release(); rerr != nil {
				err = errors.Join(err, fmt.Errorf("release the gate slot of %s: %w", s.Holder.TaskID, rerr))
			}
		}()
	}
	if load != nil {
		if err := waitLoad(ctx, load); err != nil {
			return true, err
		}
	}
	return false, fn(ctx)
}
