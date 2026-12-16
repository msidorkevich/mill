package restack

import (
	"context"

	"github.com/msidorkevich/mill/internal/store"
)

// MoveWithSlot is Move under a limit on running agents. With a tryAgent and a pipeline it first
// moves without an agent, and only a move that stopped (left untouched) is done again with the
// resolver, when tryAgent hands out a slot; the slot is released once, after the resolver, the
// gate and the verifier ended. noSlot reports a task left as it was because no slot was free:
// res is then that of the attempt without an agent. A nil tryAgent always grants a slot.
func MoveWithSlot(ctx context.Context, o Options, t store.Task, br store.Branch, tg Target,
	tryAgent func(taskID string) (release func(), ok bool)) (res Result, noSlot bool, err error) {
	if tryAgent == nil || o.Pipeline == nil {
		res, err = Move(ctx, o, t, br, tg)
		return res, false, err
	}
	probe := o
	probe.Pipeline, probe.Verify, probe.Gate, probe.ReturnConflict = nil, false, nil, true
	res, err = Move(ctx, probe, t, br, tg)
	if err != nil || res.Conflict == nil {
		return res, false, err
	}
	release, ok := tryAgent(t.ID)
	if !ok {
		return res, true, nil
	}
	defer release()
	res, err = Move(ctx, o, t, br, tg)
	return res, false, err
}
