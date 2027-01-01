// Package blockclear decides which condition clears a blocked task and whether it holds now.
package blockclear

import (
	"context"
	"fmt"
	"regexp"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// Probes answers the questions a condition asks of the world. A probe that cannot decide
// returns an error.
type Probes interface {
	// TaskLanded reports whether task id landed.
	TaskLanded(id string) (bool, error)
	// GoalLanded reports whether goal id landed.
	GoalLanded(id string) (bool, error)
	// Reachable returns nil when the API and origin can be reached.
	Reachable(ctx context.Context) error
	// BaseTip returns the current tip of the base branch of the blocked task the probes were
	// made for; Holds passes the task the condition is checked for.
	BaseTip(ctx context.Context, task string) (string, error)
	// HostWorks returns nil when the host runs agents.
	HostWorks(ctx context.Context) error
	// CIGreen reports whether the latest recorded final CI result of task is success at sha.
	// It reads what is recorded and makes no network call.
	CIGreen(ctx context.Context, task, sha string) (bool, error)
}

const unreachablePrefix = "unreachable:"

// fixGoal finds the goal a flaky-gate block reason names as the fix ("its fix is proposed as
// g143, g144; ...").
var fixGoal = regexp.MustCompile(`its fix is proposed as (g[0-9]+)`)

// Of returns the condition that clears blocked task t, whose branch is br. It is the recorded
// one; a block with none recorded gets one derived from the task's data, and operator when
// nothing is derivable.
func Of(t store.Task, br store.Branch) store.BlockClear {
	if t.BlockClear != nil {
		return *t.BlockClear
	}
	if claimwork.FlakyHeld(t, br) {
		if m := fixGoal.FindStringSubmatch(t.Reason); m != nil {
			return store.BlockClear{Kind: store.ClearGoalLands, Ref: m[1]}
		}
	}
	if t.PublishBlockCause == store.PublishBlockBaseMoved {
		return store.BlockClear{Kind: store.ClearBaseMoved, Ref: br.BaseSHA}
	}
	if len(t.Reason) >= len(unreachablePrefix) && t.Reason[:len(unreachablePrefix)] == unreachablePrefix {
		return store.BlockClear{Kind: store.ClearReachable}
	}
	return store.BlockClear{Kind: store.ClearOperator}
}

// Holds reports whether condition c holds now. A probe that cannot decide gives an error and
// false; an unknown kind is an error too.
func Holds(ctx context.Context, task string, c store.BlockClear, p Probes) (bool, error) {
	switch c.Kind {
	case store.ClearTaskLands:
		ok, err := p.TaskLanded(c.Ref)
		if err != nil {
			return false, fmt.Errorf("check whether task %s landed: %w", c.Ref, err)
		}
		return ok, nil
	case store.ClearGoalLands:
		ok, err := p.GoalLanded(c.Ref)
		if err != nil {
			return false, fmt.Errorf("check whether goal %s landed: %w", c.Ref, err)
		}
		return ok, nil
	case store.ClearReachable:
		if err := p.Reachable(ctx); err != nil {
			return false, fmt.Errorf("the API and origin are not reachable: %w", err)
		}
		return true, nil
	case store.ClearBaseMoved:
		tip, err := p.BaseTip(ctx, task)
		if err != nil {
			return false, fmt.Errorf("read the base tip: %w", err)
		}
		return tip != c.Ref, nil
	case store.ClearHostWorks:
		if err := p.HostWorks(ctx); err != nil {
			return false, fmt.Errorf("the host does not work: %w", err)
		}
		return true, nil
	case store.ClearCIGreen:
		ok, err := p.CIGreen(ctx, task, c.Ref)
		if err != nil {
			return false, fmt.Errorf("check whether CI of %s passes at %s: %w", task, strx.Short(c.Ref), err)
		}
		return ok, nil
	case store.ClearSlept:
		return true, nil
	case store.ClearOperator, store.ClearBudget:
		return false, nil
	}
	return false, fmt.Errorf("unknown block condition kind %q; update mill or clear the block by hand", c.Kind)
}

// Describe returns a short phrase saying what clears c, for messages.
func Describe(c store.BlockClear) string {
	switch c.Kind {
	case store.ClearTaskLands:
		return "clears when " + c.Ref + " lands"
	case store.ClearGoalLands:
		return "clears when " + c.Ref + " lands"
	case store.ClearReachable:
		return "clears when the API and origin are reachable"
	case store.ClearBaseMoved:
		if c.Ref == "" {
			return "clears when the base branch moves"
		}
		return "clears when the base branch moves past " + c.Ref
	case store.ClearCIGreen:
		return "clears when CI at " + strx.Short(c.Ref) + " passes"
	case store.ClearHostWorks:
		return "clears when the host works again"
	case store.ClearSlept:
		return "clears once the machine is awake"
	case store.ClearOperator:
		return "waits for the operator"
	case store.ClearBudget:
		return "waits for its budget"
	}
	return "waits for the operator (unknown condition " + c.Kind + ")"
}

// SelfClearing reports whether c clears without the operator.
func SelfClearing(c store.BlockClear) bool {
	switch c.Kind {
	case store.ClearTaskLands, store.ClearGoalLands, store.ClearReachable, store.ClearBaseMoved,
		store.ClearHostWorks, store.ClearSlept, store.ClearCIGreen:
		return true
	}
	return false
}
