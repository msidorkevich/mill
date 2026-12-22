package pipeline

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/store"
)

// blockClear says what clears a task that block just blocked with out: an unreachable agent
// run clears when the API is reachable again (a retry costs no attempt), a gate held for a
// flaky check clears when the proposed fix goal lands, and any other block (a failed verdict
// at max_attempts, a gate and verifier that disagree, ...) waits for the operator.
func blockClear(out Outcome) store.BlockClear {
	switch {
	case out.Unreachable:
		return store.BlockClear{Kind: store.ClearReachable, Free: true}
	case out.clearTask != "":
		return store.BlockClear{Kind: store.ClearTaskLands, Ref: out.clearTask, Free: true}
	case out.clearGoal != "":
		return store.BlockClear{Kind: store.ClearGoalLands, Ref: out.clearGoal}
	}
	return store.BlockClear{Kind: store.ClearOperator}
}

// recordBlockClear records what clears the blocked task id.
func (p *Pipeline) recordBlockClear(ctx context.Context, id string, out Outcome) error {
	c := blockClear(out)
	if err := p.Store.SetBlockClear(context.WithoutCancel(ctx), id, c); err != nil {
		return fmt.Errorf("task %s is blocked, but what clears the block (%s) was not recorded: %w; retry it by hand with `mill task retry %s`", id, c.Kind, err, id)
	}
	return nil
}
