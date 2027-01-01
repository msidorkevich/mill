package gatecmd

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/integrate"
	"github.com/msidorkevich/mill/internal/strx"
)

// Hooks are what the caller of RunSpec adds around the gate. Every field is optional.
type Hooks struct {
	// Prefix starts the progress lines written to Deps.Log, e.g. "gate 7" or a task id.
	Prefix string
	// LogID names the default log directory and the throwaway worktree of a gate whose input
	// has no log_dir or dir; 0 means the input must set log_dir.
	LogID int64
	// Rerun re-runs the failing commands once. It is ignored when Triage
	// is set, which re-runs them itself.
	Rerun bool
	// Triage triages a failed gate that ran commands (see gate.Request.Triage); the outcome's
	// Result is then the triaged gate.
	Triage *gate.Triage
	// Slot runs the gate inside a gate slot; the caller of a queued gate holds its own.
	Slot *gate.Slot
	// OnLoadWait is called once, with the load, when the gate starts to wait for the load to drop.
	OnLoadWait func(load float64)
	// OnRerun is gate.Options.OnRerun: it is told when a re-run of failed tests starts and ends.
	OnRerun func(ctx context.Context, step string) error
	// OnReuse is called when a recorded pass is reused, with the pass and the task that recorded it.
	OnReuse func(ctx context.Context, g gate.Result, reusedFrom string) error
	// OnAcquired, Leftovers and Record are those of gate.Request.
	OnAcquired func() error
	Leftovers  gate.LeftoverRecorder
	Record     func(ctx context.Context, g gate.Result) error
}

// ran is what run found.
type ran struct {
	Result gate.Result
	Rerun  integrate.Rerun
	Triage *gate.TriageOutcome
}

// SpecOutcome is what RunSpec did.
type SpecOutcome struct {
	Result     gate.Result         // the gate result, with a re-run or a triage folded in
	Reused     bool                // a recorded pass of the same tree and fingerprint was reused
	ReusedFrom string              // the task that recorded the reused pass
	Reason     string              // for a reuse, why it passed
	Triage     *gate.TriageOutcome // what triage found; nil when it did not run
	Ran        gate.Result         // the first run of the commands, before a re-run or a triage
	Tree       string              // the tree gated
}

// ReusedSpec returns the recorded pass of in's tree and fingerprint without running anything;
// ok is false when there is none. A reuse calls h.OnReuse. Errors of the hook are returned.
func ReusedSpec(ctx context.Context, d Deps, in Input, h Hooks) (SpecOutcome, bool, error) {
	if in.Commit == "" || in.Fingerprint == "" {
		return SpecOutcome{}, false, fmt.Errorf("gate of %s: the commit and the fingerprint are required; pass both", label(in))
	}
	tree, err := gitx.TreeOf(ctx, d.Paths.Root, in.Commit)
	if err != nil {
		return SpecOutcome{}, false, fmt.Errorf("gate of %s: read the tree of %s: %w; check that the commit exists", label(in), strx.Short(in.Commit), err)
	}
	prev, ok, err := d.Store.PassedGate(ctx, tree, in.Fingerprint)
	if err != nil || !ok {
		return SpecOutcome{Tree: tree}, false, err
	}
	var g gate.Result
	if err := json.Unmarshal(prev.Result, &g); err != nil {
		return SpecOutcome{}, false, fmt.Errorf("gate of %s: read the recorded pass of tree %s: %w", label(in), strx.Short(tree), err)
	}
	g.Passed = true
	reason := fmt.Sprintf("passed: reused the pass of tree %s", strx.Short(tree))
	if prev.TaskID != "" {
		reason += " recorded by " + prev.TaskID
	}
	if h.OnReuse != nil {
		if err := h.OnReuse(ctx, g, prev.TaskID); err != nil {
			return SpecOutcome{}, false, err
		}
	}
	return SpecOutcome{Result: g, Reused: true, ReusedFrom: prev.TaskID, Reason: reason, Tree: tree}, true, nil
}

// RunSpec runs the gate of in synchronously, without a queue row: it reuses a recorded pass of
// the same tree and fingerprint, or runs the commands (with one re-run of failing ones, or the
// triage of h) and records a pass outright for reuse. Errors from h's callbacks and from the
// slot are returned as they are.
func RunSpec(ctx context.Context, d Deps, in Input, h Hooks) (SpecOutcome, error) {
	out, ok, err := ReusedSpec(ctx, d, in, h)
	if err != nil || ok {
		return out, err
	}
	tree := out.Tree
	cfg := d.Config()
	if err := waitPower(ctx, d, h.Prefix); err != nil {
		return SpecOutcome{}, err
	}
	r, err := run(ctx, d, cfg, in, h)
	if err != nil {
		return SpecOutcome{Result: r.Result, Tree: tree}, err
	}
	if err := ctx.Err(); err != nil {
		return SpecOutcome{Tree: tree}, fmt.Errorf("gate of %s interrupted: %w", label(in), err)
	}
	g := r.Result
	if r.Triage != nil {
		g = r.Triage.Gate
	}
	if h.Triage == nil {
		if err := integrate.CannotRun(g); err != nil {
			g.Passed = false
			g.Reason = "the gate could not run: " + err.Error()
			return SpecOutcome{Result: g, Tree: tree}, nil
		}
		if !g.Passed && r.Rerun.Passed {
			g.Passed = true
			g.Reason = passedOnRerun(r.Rerun.Commands)
		}
	}
	// Only a pass outright is reused: a flaky pass or one with skipped commands is not.
	if !in.NoRecordPass && g.Passed && g.Reason == "" && r.Triage == nil && !slices.ContainsFunc(g.Commands, func(c gate.CmdResult) bool { return c.Skipped }) {
		res, err := json.Marshal(g)
		if err != nil {
			return SpecOutcome{}, fmt.Errorf("encode the gate result of %s: %w", label(in), err)
		}
		if err := d.Store.RecordGatePass(ctx, tree, in.Fingerprint, in.TaskID, res); err != nil {
			return SpecOutcome{}, err
		}
	}
	return SpecOutcome{Result: g, Triage: r.Triage, Ran: r.Result, Tree: tree}, nil
}
