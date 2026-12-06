package gate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/sysload"
)

// LeftoverRecorder records the processes the commands of a gate left running, which the
// gate killed. step names the run, e.g. "gate".
type LeftoverRecorder interface {
	RecordLeftovers(ctx context.Context, step string, g Result) error
}

// Reuse asks Check to reuse a stored passing gate of the same tree and commands instead
// of running the gate.
type Reuse struct {
	Store       *store.Store
	Tree        string // the tree SHA of the gated head
	Fingerprint string // store.GateFingerprint of the gate's commands
	// OnReuse is called on a hit with the stored result and the task whose gate passed.
	// The caller sets its phase, writes its event and log there.
	OnReuse func(ctx context.Context, g Result, reusedFrom string) error
}

// Slot asks Check to run the gate inside one of Max gate slots shared by every mill
// process on Store.
type Slot struct {
	Store  *store.Store
	Holder store.GateHolder
	Max    int
	Poll   time.Duration
	OnWait func() // called once when every slot is held and Check starts to wait
}

// LoadWait asks Check to wait, once it holds its slot, until the machine's 1-minute load is
// at most Max before it runs the commands.
type LoadWait struct {
	Probe sysload.Probe
	Max   float64       // gate_max_load; 0 never probes
	Wait  time.Duration // the longest wait; after it the gate starts anyway
	Poll  time.Duration // how often the load is read while waiting; 0 means a second
	Now   func() time.Time
	// OnWait is called once, with the load, when the gate starts to wait.
	OnWait func(load float64)
	// Logf records a gate that started without the load dropping: the wait timed out or
	// the load could not be read.
	Logf func(format string, args ...any)
}

// Request describes one gate check. Every step but the run is optional and runs only when
// its field is set.
type Request struct {
	Options Options          // what Run runs
	Now     func() time.Time // the clock for Outcome.Started; defaults to time.Now

	Reuse *Reuse // step 1: reuse a stored pass of the same tree and commands
	Slot  *Slot  // step 2: run inside a gate slot
	// Load waits, inside the slot and before OnAcquired, for the load to drop to its Max.
	Load *LoadWait
	// OnAcquired runs right after the slot is taken (or before the run when there is no
	// slot); an error ends Check.
	OnAcquired func() error
	// Leftovers records the leftover processes of the run, with step "gate", even when ctx
	// is done. An error ends Check.
	Leftovers LeftoverRecorder
	// Record is the caller's result event. It gets the original ctx: the caller decides
	// how to treat an interrupted gate. An error ends Check.
	Record func(ctx context.Context, g Result) error
	// RecordPass stores the result for reuse when ctx is not done and the gate passed
	// outright. It needs Reuse (the tree and fingerprint) and Slot (the holder's task).
	RecordPass bool
	// Triage triages a failed gate that ran commands, when ctx is not done, inside the same
	// slot, after the pass record and before Then. Its outcome is in Outcome.Triage.
	Triage *Triage
	// Then is a follow-up that runs while the slot is still held, after the pass record and
	// triage. It gets the triaged gate (TriageOutcome.Gate) when triage ran, else the gate.
	Then func(ctx context.Context, g Result) error
}

// Outcome is what Check did.
type Outcome struct {
	Result  Result
	Reused  bool      // the result is a stored pass; no command ran and no slot was taken
	Started time.Time // when the run began; zero when the gate did not run
	// Interrupted is set when ctx was done while waiting for a slot or for the load to drop:
	// nothing ran, and a slot taken was released. The returned error wraps ctx.Err().
	Interrupted bool
	// Triage is what triage found; nil when it did not run.
	Triage *TriageOutcome
}

// Check runs a gate with its surrounding steps, in this order, each only when r asks for
// it: reuse of a stored pass, a gate slot, the load wait, OnAcquired, the run, leftovers, Record, the pass
// record, triage, Then. The slot, once taken, is released on every path; a release error is
// joined to the returned error.
func Check(ctx context.Context, r Request) (out Outcome, err error) {
	if r.RecordPass && (r.Reuse == nil || r.Slot == nil) {
		return out, errors.New("gate check: RecordPass needs Reuse (tree and fingerprint) and Slot (the holder's task)")
	}
	if r.Triage != nil && r.Triage.CheckBase && r.Triage.BaseDir == nil {
		return out, errors.New("gate check: Triage.CheckBase needs Triage.BaseDir (the worktree at the starting point)")
	}
	if r.Reuse != nil {
		g, from, ok, err := reused(ctx, r.Reuse)
		if err != nil {
			return out, err
		}
		if ok {
			out.Result, out.Reused = g, true
			if r.Reuse.OnReuse != nil {
				if err := r.Reuse.OnReuse(ctx, g, from); err != nil {
					return out, err
				}
			}
			return out, nil
		}
	}
	if r.Slot != nil {
		s := r.Slot
		release, err := s.Store.AcquireGateSlot(ctx, s.Holder, s.Max, s.Poll, s.OnWait)
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				// Interrupted while waiting: no slot was taken.
				out.Interrupted = true
				if !errors.Is(err, cerr) {
					err = fmt.Errorf("%w: %w", err, cerr)
				}
			}
			return out, err
		}
		defer func() {
			if rerr := release(); rerr != nil {
				err = errors.Join(err, fmt.Errorf("release the gate slot of %s: %w", s.Holder.TaskID, rerr))
			}
		}()
	}
	if r.Load != nil {
		if err := waitLoad(ctx, r.Load); err != nil {
			out.Interrupted = true
			return out, err
		}
	}
	if r.OnAcquired != nil {
		if err := r.OnAcquired(); err != nil {
			return out, err
		}
	}
	now := r.Now
	if now == nil {
		now = time.Now
	}
	out.Started = now()
	out.Result = Run(ctx, r.Options)
	if r.Leftovers != nil {
		if err := r.Leftovers.RecordLeftovers(context.WithoutCancel(ctx), "gate", out.Result); err != nil {
			return out, err
		}
	}
	if r.Record != nil {
		if err := r.Record(ctx, out.Result); err != nil {
			return out, err
		}
	}
	// A result with skipped commands is never a pass to reuse.
	if r.RecordPass && ctx.Err() == nil && out.Result.Passed && !slices.ContainsFunc(out.Result.Commands, func(c CmdResult) bool { return c.Skipped }) {
		res, err := json.Marshal(out.Result)
		if err != nil {
			return out, fmt.Errorf("encode the gate result of %s: %w", r.Slot.Holder.TaskID, err)
		}
		if err := r.Reuse.Store.RecordGatePass(ctx, r.Reuse.Tree, r.Reuse.Fingerprint, r.Slot.Holder.TaskID, res); err != nil {
			return out, err
		}
	}

	g := out.Result
	if r.Triage != nil && !out.Result.Passed && ctx.Err() == nil && len(out.Result.Commands) > 0 {
		t, err := triage(ctx, r.Triage, r.Options, r.Leftovers, out.Result)
		out.Triage = &t
		if err != nil {
			return out, err
		}
		g = t.Gate
	}
	if r.Then != nil {
		if err := r.Then(ctx, g); err != nil {
			return out, err
		}
	}
	return out, nil
}

// waitLoad waits until the load of l.Probe is at most l.Max, l.Wait passes or ctx is done;
// only the last returns an error, which wraps ctx.Err(). A load that cannot be read is
// logged and ends the wait.
func waitLoad(ctx context.Context, l *LoadWait) error {
	if l.Max <= 0 {
		return nil
	}
	now := l.Now
	if now == nil {
		now = time.Now
	}
	logf := l.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	load, err := l.Probe.Load1()
	if err != nil {
		logf("gate: could not read the load average, starting without waiting for it: %v", err)
		return nil
	}
	if load <= l.Max {
		return nil
	}
	if l.OnWait != nil {
		l.OnWait(load)
	}
	poll := l.Poll
	if poll <= 0 {
		poll = time.Second
	}
	start := now()
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("interrupted while waiting for the load (%.2f) to drop to gate_max_load %g: %w", load, l.Max, ctx.Err())
		case <-t.C:
		}
		if load, err = l.Probe.Load1(); err != nil {
			logf("gate: could not read the load average after waiting %s, starting: %v", now().Sub(start).Round(time.Millisecond), err)
			return nil
		}
		if load <= l.Max {
			return nil
		}
		if waited := now().Sub(start); waited >= l.Wait {
			logf("gate: load %.2f is still above gate_max_load %g after waiting %s; starting anyway", load, l.Max, waited.Round(time.Millisecond))
			return nil
		}
	}
}

// reused returns the stored passing gate for the tree and fingerprint of u and the task
// whose gate passed; ok is false when the gate must run.
func reused(ctx context.Context, u *Reuse) (g Result, from string, ok bool, err error) {
	prev, ok, err := u.Store.PassedGate(ctx, u.Tree, u.Fingerprint)
	if err != nil || !ok {
		return g, "", false, err
	}
	if err := json.Unmarshal(prev.Result, &g); err != nil {
		return Result{}, "", false, fmt.Errorf("the stored gate result of tree %s is unreadable: %w", u.Tree, err)
	}
	if !g.Passed {
		return Result{}, "", false, fmt.Errorf("the stored gate result of tree %s is not a pass", u.Tree)
	}
	return g, prev.TaskID, true, nil
}
