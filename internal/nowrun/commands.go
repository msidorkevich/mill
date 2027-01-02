package nowrun

import (
	"context"
	"errors"
	"fmt"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/store"
)

// commandRows lists every queued and running command of the command queue, an agent command as
// a KindAgent row. A claimed command
// that has not started waits on its Waiting note; a queued one on what o.QueuedWaits says.
// A running command with a step has a second row for the step right after its own.
func commandRows(ctx context.Context, s *store.Store, o Options) ([]Row, error) {
	if o.QueuedWaits == nil {
		return nil, errors.New("Options.QueuedWaits is nil; pass a closure over store.QueuedCommandWaits with the configured max_parallel_gates")
	}
	cmds, err := s.CommandQueue(ctx)
	if err != nil {
		return nil, err
	}
	if len(cmds) == 0 {
		return nil, nil
	}
	waits, err := o.QueuedWaits(ctx)
	if err != nil {
		return nil, fmt.Errorf("read why queued commands wait: %w", err)
	}
	var out []Row
	for _, c := range cmds {
		r := Row{Kind: KindCommand, TaskID: c.TaskID, What: c.Kind, State: c.State, Holder: c.Holder, commandID: c.ID}
		branches, probe := gatecmd.CombinedProbe(c)
		if probe {
			r.What = gatecmd.CombinedLabel
			r.Branches = branches
		}
		switch {
		case !c.StartedAt.IsZero():
			r.Since = c.StartedAt
		case !c.ClaimedAt.IsZero():
			r.Since = c.ClaimedAt
			r.Waits = c.Waiting
		default:
			r.Since = c.QueuedAt
		}
		if c.State == store.CommandQueued {
			r.Waits = waits[c.ID]
		}
		if c.Kind == store.CommandAgent {
			in, err := agentcmd.ParseInput(c)
			if err != nil {
				return nil, err
			}
			r.Kind, r.What, r.State, r.CommandState = KindAgent, in.Role, fmt.Sprintf("#%d", in.Attempt), c.State
		}
		out = append(out, r)
		if c.State == store.CommandRunning && c.Step != "" {
			out = append(out, Row{Kind: KindCommand, TaskID: c.TaskID, What: c.Step, State: c.State,
				Holder: c.Holder, Since: c.StepSince, Branches: r.Branches, step: true})
		}
	}
	return out, nil
}
