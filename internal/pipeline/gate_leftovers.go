package pipeline

import (
	"context"
	"strings"

	"github.com/msidorkevich/mill/internal/gate"
)

// logGateRunLeftovers logs and records the processes the commands of a gate run outside the
// task gate (triage re-runs, the base check, the merge check) left running, which the gate
// killed. label names the run, e.g. "triage rerun". A failure to record is logged as a
// warning: it never fails the caller. It records even when ctx is done, since the processes
// were killed all the same.
func (p *Pipeline) logGateRunLeftovers(ctx context.Context, taskID, label string, g gate.Result) {
	ctx = context.WithoutCancel(ctx)
	for _, c := range g.Commands {
		if len(c.Leftover) == 0 {
			continue
		}
		p.logf("%s %s: killed %d leftover process(es) started by the gate: %s", taskID, label, len(c.Leftover), strings.Join(c.Leftover, ", "))
		data := map[string]any{"role": "gate", "phase": label, "cmd": c.Cmd, "commands": c.Leftover}
		if _, err := p.Store.AppendEvent(ctx, "leftover_killed", "", taskID, data); err != nil {
			p.logf("%s %s: warning: could not record the killed leftover processes: %v", taskID, label, err)
		}
	}
}

// gateLeftovers records the leftover processes of the runs of one task gate for
// gate.Check: the gate's own (step "gate") as the attempt's, whose recording failure fails
// the gate, and the triage runs' by step, whose recording failure is only a warning.
type gateLeftovers struct {
	p      *Pipeline
	taskID string
	n      int
}

func (r gateLeftovers) RecordLeftovers(ctx context.Context, step string, g gate.Result) error {
	if step == "gate" {
		return r.p.logGateLeftovers(ctx, r.taskID, r.n, g)
	}
	r.p.logGateRunLeftovers(ctx, r.taskID, step, g)
	return nil
}

// logGateLeftovers logs and records the processes the gate's commands left running, which
// the gate killed.
func (p *Pipeline) logGateLeftovers(ctx context.Context, taskID string, n int, g gate.Result) error {
	for _, c := range g.Commands {
		if len(c.Leftover) == 0 {
			continue
		}
		p.logf("%s a%d: killed %d leftover process(es) started by the gate: %s", taskID, n, len(c.Leftover), strings.Join(c.Leftover, ", "))
		data := map[string]any{"n": n, "role": "gate", "cmd": c.Cmd, "commands": c.Leftover}
		if _, err := p.Store.AppendEvent(ctx, "leftover_killed", "", taskID, data); err != nil {
			return err
		}
	}
	return nil
}
