package publish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/sysload"
)

// queuedGatePriority is the priority of the gate commands GateAtHead queues, that of the
// keeper's re-gates: they get a freed gate slot before the task gates of the pipeline, start
// also when max_in_flight is reached (the caller may be in flight itself), and a keeper pass acts on one whose wait was interrupted as on its own.
const queuedGatePriority = 1

// runsQueuedGates reports whether ctx is that of a run whose executor runs gate commands
// (pipeline.WithGateEnd).
func runsQueuedGates(ctx context.Context) bool {
	return (&pipeline.Pipeline{}).HasGateEnd(ctx)
}

// queuedGate is GateAtHead through the command queue: it queues the gate of br's head, or joins
// the gate command of the same key that is queued or running, and returns its result once it
// ends. The command runs in a throwaway worktree, so it can outlive the wait: when ctx ends,
// the wait ends and the command is left to the queue.
func queuedGate(ctx context.Context, o Options, t store.Task, br store.Branch, phase, tree string) (gate.Result, error) {
	logDir := filepath.Join(o.Paths.Runs, t.ID, phase)
	in, err := gateInput(ctx, o, t, br, phase, logDir)
	if err != nil {
		return gate.Result{}, err
	}
	in.Dir, in.Root, in.Awaited = "", o.Paths.Root, true
	// A gate that is queued waits for the load first, here, as a task's gate does; one that is
	// joined does not: its own commands may be that load.
	joins, err := gateActive(ctx, o.Store, gatecmd.Key(tree, in.Fingerprint))
	if err != nil {
		return gate.Result{}, fmt.Errorf("%s: %w", in.Label, err)
	}
	if !joins {
		in.NoLoadWait = true
		if err := waitLoad(ctx, o, t.ID, logDir); err != nil {
			return gate.Result{}, fmt.Errorf("%s: %w", in.Label, err)
		}
	}
	var g gate.Result
	var tg *gatecmd.Triaged
	for {
		id, err := gatecmd.Queue(ctx, o.Store, in, queuedGatePriority, fmt.Sprintf("%s gate at %s", phase, in.Commit), time.Now())
		if err != nil {
			return gate.Result{}, fmt.Errorf("%s: %w", in.Label, err)
		}
		if o.Out != nil {
			fmt.Fprintf(o.Out, "%s: waiting for gate command %d\n", t.ID, id)
		}
		if err := awaitGate(ctx, o, t.ID, id); err != nil {
			return gate.Result{}, fmt.Errorf("%s: %w", in.Label, err)
		}
		var status, reason string
		if g, tg, status, reason, err = gatecmd.ResultTriaged(ctx, o.Store, id); err != nil {
			return gate.Result{}, fmt.Errorf("%s: %w (the command ended %s: %s)", in.Label, err, status, reason)
		}
		if status != store.CommandSkipped {
			break
		}
		// A joined command of another task with the same tree is skipped when that task's head
		// moves: the gate is still needed while this head stands.
		head, err := gitx.RevParse(ctx, o.Paths.Root, "refs/heads/"+br.Name)
		if err != nil {
			return gate.Result{}, fmt.Errorf("%s: read the head of %s after gate command %d was skipped: %w", in.Label, br.Name, id, err)
		}
		if head != in.Commit {
			return gate.Result{}, fmt.Errorf("%s: gate command %d was skipped: %s; try again at the new head %s", in.Label, id, reason, strx.Short(head))
		}
	}
	return queuedResult(ctx, o, t, br, phase, tree, g, tg)
}

// gateActive reports whether a gate command of key is queued or running.
func gateActive(ctx context.Context, s *store.Store, key string) (bool, error) {
	q, err := s.CommandQueue(ctx)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(q, func(c store.Command) bool { return c.Kind == store.CommandGate && c.Key == key }), nil
}

// joinLoad is a load probe that reads gate_max_load and gate_load_wait from cfg before every
// reading, so that a config change applies to a wait in progress.
type joinLoad struct {
	sysload.Probe
	lw  *gate.LoadWait
	cfg func() config.Config
}

func (p *joinLoad) refresh() {
	cfg := p.cfg()
	p.lw.Max, p.lw.Wait = cfg.MaxLoad(p.CPUs()), cfg.GateLoadWait.Duration
	if p.lw.Wait <= 0 {
		p.lw.Max = 0
	}
}

func (p *joinLoad) Load1() (float64, error) {
	p.refresh()
	if p.lw.Max <= 0 {
		return 0, nil
	}
	return p.Probe.Load1()
}

// waitLoad waits for the machine's load to drop below gate_max_load, for gate_load_wait at most.
// logDir is where the gate's logs will go.
func waitLoad(ctx context.Context, o Options, taskID, logDir string) error {
	p := &joinLoad{Probe: o.LoadProbe, cfg: o.Config}
	if p.Probe == nil {
		p.Probe = LoadWaitSystem()
	}
	if p.cfg == nil {
		p.cfg = ConfigFrom(ctx)
	}
	if p.cfg == nil {
		p.cfg = func() config.Config { return o.Cfg }
	}
	poll := o.LoadPoll
	if poll <= 0 {
		poll = DefaultLoadPoll
	}
	p.lw = &gate.LoadWait{Probe: p, Poll: poll, Logf: func(format string, a ...any) {
		if o.Out != nil {
			fmt.Fprintf(o.Out, taskID+": "+format+"\n", a...)
		}
	}}
	p.refresh()
	var actErr error
	waited := false
	p.lw.OnWait = func(l float64) {
		waited = true
		actErr = errors.Join(gateActivity(o, store.PhaseLoadWait), advanceMove(ctx, o, taskID, store.MovePhaseGating, logDir))
		if o.Out != nil {
			fmt.Fprintf(o.Out, "%s: waiting for load (%.2f > gate_max_load %g)\n", taskID, l, p.lw.Max)
		}
	}
	if err := errors.Join(gate.WaitLoad(ctx, p.lw), actErr); err != nil || !waited {
		return err
	}
	return gateActivity(o, "waiting for gate")
}

// advanceMove changes the move phase of a task being moved; it records nothing for another.
func advanceMove(ctx context.Context, o Options, taskID, step, logDir string) error {
	if err := o.Store.AdvanceMovePhase(ctx, taskID, step, logDir); err != nil {
		return fmt.Errorf("record move phase %q on its claim: %w", step, err)
	}
	return nil
}

// awaitGate waits until the gate command id ends, advancing the move phase of a task being
// moved as the command waits and runs. It needs no end signal of the executor: the run cancels
// ctx when its executor fails.
func awaitGate(ctx context.Context, o Options, taskID string, id int64) error {
	poll := o.GateSlotPoll
	if poll <= 0 {
		poll = DefaultGateSlotPoll
	}
	tick := time.NewTicker(poll)
	defer tick.Stop()
	last := ""
	for {
		c, err := o.Store.CommandByID(ctx, id)
		if err != nil {
			return err
		}
		if c.State != last {
			last = c.State
			switch c.State {
			case store.CommandQueued:
				err = advanceMove(ctx, o, taskID, store.MovePhaseWaitingForSlot, "")
			case store.CommandRunning:
				err = advanceMove(ctx, o, taskID, store.MovePhaseGating, gateLogDir(o, c))
			default:
				return nil
			}
			if err != nil {
				return err
			}
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return fmt.Errorf("wait for gate command %d: %w; the command stays in the queue", id, ctx.Err())
		}
	}
}

// gateLogDir is where the gate command c writes its logs: a joined one has its own directory.
func gateLogDir(o Options, c store.Command) string {
	var in gatecmd.Input
	if err := json.Unmarshal(c.Input, &in); err == nil && in.LogDir != "" {
		return in.LogDir
	}
	return filepath.Join(o.Paths.Runs, "gates", strconv.FormatInt(c.ID, 10))
}

// queuedResult records g, the result of the gate command GateAtHead waited for, and decides as
// a gate run at once does: on what the command's triage tg found, whoever queued the command;
// nil means no command failed or it did not triage. With gate_rerun off its first run counts.
func queuedResult(ctx context.Context, o Options, t store.Task, br store.Branch, phase, tree string, g gate.Result, tg *gatecmd.Triaged) (gate.Result, error) {
	left := leftovers{o: o, id: t.ID, phase: phase}
	first := g
	if tg != nil {
		first = tg.Ran
	}
	if err := left.RecordLeftovers(ctx, "gate", first); err != nil {
		return gate.Result{}, err
	}
	if tg != nil {
		for _, l := range tg.Leftovers {
			if err := left.RecordLeftovers(ctx, l.Step, l.Result); err != nil {
				return gate.Result{}, err
			}
		}
	}
	if ctx.Err() != nil {
		return gate.Result{}, fmt.Errorf("gate re-run interrupted: %w", ctx.Err())
	}
	if err := recordGate(ctx, o, t, br, first, phase, map[string]any{"tree": tree}); err != nil {
		return gate.Result{}, err
	}
	if tg == nil || !o.Cfg.GateRerun {
		return heldForFixGoal(ctx, o, t, br, phase, first)
	}
	tr := tg.Outcome
	if len(tr.Flaky) > 0 {
		fix, err := recordFlaky(ctx, o, t, br, phase, tr.Flaky, tr.FlakyTests, tr.FlakyRuns)
		if err != nil {
			return gate.Result{}, err
		}
		if tr.Gate.Passed && phase != PhaseRebase {
			return gate.Result{}, flakyGate(ctx, o, t, br, phase, tr.Flaky, tr.FlakyTests, tr.FlakyRuns, fix)
		}
	}
	return heldForFixGoal(ctx, o, t, br, phase, tr.Gate)
}
