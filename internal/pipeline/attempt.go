package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// agentWork is what an agent needs to run, built once its attempt has started.
type agentWork struct {
	model, why  string // the model and why it was chosen
	prompt      string
	schema      json.RawMessage
	tools       []string
	timeout     time.Duration
	dir, logDir string
}

// attemptCommand is one attempt on its way through the command queue. Its methods are the job
// of the agent command; all of them run in the goroutine of runAttempt.
type attemptCommand struct {
	p       *Pipeline
	t       store.Task
	n       int
	role    runner.Role
	limits  budget.Limits
	restore bool
	build   func(ctx context.Context) (agentWork, error)
	start   store.BudgetStart
	slot    AgentSlot

	st       agentStart
	released bool      // the agent slot was given up for a budget wait
	restored bool      // the task got its phase and reason back
	wait     string    // the wait the last budget check found, "" when none
	checked  time.Time // when that check was made
	ar       agentRun
	err      error // why the agent could not run or failed; it also ends the command failed
}

// roleFix is the role of the agent command of a keeper fixer, whose attempt row has the role
// implementer.
const roleFix = "fix"

// commandRole is the role of the agent command that runs role under ctx.
func commandRole(ctx context.Context, role runner.Role) string {
	if role == runner.RoleImplementer && fixerOrigin(ctx) {
		return roleFix
	}
	return string(role)
}

// runAttempt runs the next agent of t, which runs role under limits, as an agent command of
// the queue: the command stays queued while only running attempts keep the agent from fitting
// the task and goal budgets (BG2), with the task in PhaseBudgetWait and its agent slot given
// up. Once it fits, the attempt row is inserted, build says what the agent needs, and the
// agent runs. With restore the task gets the phase and reason of t back after a wait;
// otherwise the caller sets them. The agent did not run when the id of the returned agentStart
// is 0: its stop says why, unless an error is returned.
func (p *Pipeline) runAttempt(ctx context.Context, t store.Task, n int, role runner.Role, limits budget.Limits, restore bool,
	build func(ctx context.Context) (agentWork, error)) (agentStart, agentRun, error) {
	a := &attemptCommand{p: p, t: t, n: n, role: role, limits: limits, restore: restore, build: build,
		start: p.budgetStart(ctx, t, n, role, limits), slot: AgentSlotFrom(ctx)}
	// Check reads the budget only every budgetPoll, so the shorter poll serves both.
	d := agentcmd.Deps{Store: p.Store, Now: p.now, Poll: min(p.budgetPoll(), p.gateAwaitPoll())}
	in := agentcmd.Input{Task: t.ID, Attempt: n, Role: commandRole(ctx, role)}
	err := agentcmd.Run(ctx, d, in, 0, fmt.Sprintf("run the %s of attempt %d", in.Role, n),
		agentcmd.Job{Runner: p.runnerName(role), Check: a.check, Run: a.run})
	switch {
	case err == nil:
	case ctx.Err() != nil:
		// The run's own end is no failure of the command; anything else in err is.
		pure := onlyError(err, ctx.Err())
		if a.st.id == 0 && a.st.stop == "" && a.err == nil {
			a.st.stop = "interrupted"
			if !pure {
				p.logf("%s a%d: warning: interrupted before the %s started: %v", t.ID, n, role, err)
			}
			err = nil
		} else if pure {
			err = nil
		}
	case errors.Is(err, agentcmd.ErrPaused):
		a.st.paused, a.st.stop = true, AuthReason(p.runnerName(role))
		err = nil
	}
	return a.st, a.ar, errors.Join(a.err, err, a.endWait(ctx))
}

// check is the budget check of the command: it returns the wait reason while only running
// attempts keep the agent from fitting. It takes the agent slot back before it lets the agent
// start.
func (a *attemptCommand) check(ctx context.Context) (string, error) {
	if a.wait != "" && time.Since(a.checked) < a.p.budgetPoll() {
		return a.wait, nil
	}
	a.wait, a.checked = "", time.Now()
	d, err := a.p.Store.CheckBudget(ctx, a.start)
	if err != nil {
		return "", a.startError(err)
	}
	switch {
	case d.Verdict == store.BudgetWait:
		a.release()
		if err := a.p.showBudgetWait(ctx, a.t, a.start, d, &a.st); err != nil {
			return "", a.startError(err)
		}
		a.wait = a.p.budgetWaitReason(d)
	case d.Verdict == store.BudgetFits && a.released:
		if err := a.p.acquire(ctx, a.slot, a.role); err != nil {
			if errors.Is(err, ErrAgentsPaused) {
				err = fmt.Errorf("%w: %w", agentcmd.ErrPaused, err)
			}
			return "", a.startError(err)
		}
		a.released = false
	}
	return a.wait, nil
}

// run starts the attempt when the budget still covers it and runs its agent. What keeps the
// agent from running or fails it is kept in a for the caller and ends the command failed.
func (a *attemptCommand) run(ctx context.Context) (agentcmd.End, error) {
	decide := a.p.Store.StartAttemptInBudget
	if a.released {
		// check found the budget exhausted and did not take the slot back: start nothing
		// without it, should the budget fit by now.
		decide = a.p.Store.CheckBudget
	}
	d, err := decide(ctx, a.start)
	if err != nil {
		return agentcmd.End{}, a.startError(err)
	}
	if d.Verdict == store.BudgetWait {
		a.release()
	}
	if d.Verdict == store.BudgetBlock {
		if err := a.p.blockStart(ctx, a.t, a.role, d, &a.st); err != nil {
			return agentcmd.End{}, err
		}
		return failed(a.st.stop), nil
	}
	if a.released {
		return agentcmd.End{}, agentcmd.ErrNotReady
	}
	a.st.id = d.AttemptID
	w, err := a.prepare(ctx)
	if err != nil {
		a.err = errors.Join(err, a.p.cancelStart(ctx, a.st.id))
		a.st.id = 0
		return failed(a.err.Error()), nil
	}
	a.ar, a.err = a.p.agent(ctx, a.t, a.st.id, a.n, a.role, w.model, w.why, w.prompt, w.schema, w.tools, a.limits, w.timeout, w.dir, w.logDir)
	return a.end(w.logDir), nil
}

// prepare ends the task's budget wait and builds what the agent needs.
func (a *attemptCommand) prepare(ctx context.Context) (agentWork, error) {
	if err := a.endWait(ctx); err != nil {
		return agentWork{}, err
	}
	return a.build(ctx)
}

// end is how the command ends after its agent ran.
func (a *attemptCommand) end(logDir string) agentcmd.End {
	res := a.ar.res
	switch {
	case a.err != nil:
		return failed(a.err.Error())
	case a.ar.stop != "":
		e := failed(a.ar.stop)
		if a.ar.authExpired {
			e.PauseRunner = a.p.runnerName(a.role)
		}
		return e
	case res.Status != runner.StatusOK:
		return failed(fmt.Sprintf("the %s run ended %s: %s", a.role, res.Status, res.Error))
	}
	e := agentcmd.End{State: store.CommandDone, Outcome: string(res.Status)}
	if len(res.Output) > 0 {
		e.ResultRef = filepath.Join(logDir, string(a.role)+".output.json") // where agent wrote it
	}
	return e
}

// release gives up the agent slot until the agent may start.
func (a *attemptCommand) release() {
	a.slot.Release()
	a.released = true
}

// endWait gives the task its phase and reason back once, when it waited and restore is set.
func (a *attemptCommand) endWait(ctx context.Context) error {
	if !a.restore || !a.st.waited || a.restored {
		return nil
	}
	a.restored = true
	return a.p.endBudgetWait(context.WithoutCancel(ctx), a.t)
}

func (a *attemptCommand) startError(err error) error {
	return fmt.Errorf("start the %s of attempt %d: %w", a.role, a.n, err)
}

func failed(outcome string) agentcmd.End {
	return agentcmd.End{State: store.CommandFailed, Outcome: outcome}
}

// onlyError reports whether err wraps nothing but target.
func onlyError(err, target error) bool {
	if err == target {
		return true
	}
	switch e := err.(type) {
	case interface{ Unwrap() error }:
		return onlyError(e.Unwrap(), target)
	case interface{ Unwrap() []error }:
		for _, w := range e.Unwrap() {
			if !onlyError(w, target) {
				return false
			}
		}
		return true
	}
	return false
}
