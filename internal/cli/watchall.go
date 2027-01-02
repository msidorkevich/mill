package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/store"
)

// watchNotWatched is the stop reason of a goal's watch record when the goal leaves the watch of
// every goal without landing (it no longer has a published, verified or queued task).
const watchNotWatched = "not watched"

// watchedGoals lists the goals of the current repository that the keeper passes of `mill run` keep, in
// goal order: those not landed with at least one published, verified or queued (approved and
// verified) task, a task with queued or running keeper work (a fixer that runs leaves its
// task out of the published statuses until it ends, and the watch waits for it), or a task
// blocked by a publish refused after the base moved (the pass retries it once its parent landed).
func watchedGoals(ctx context.Context, s *store.Store) ([]store.Goal, error) {
	goals, err := s.ListGoals(ctx)
	if err != nil {
		return nil, fmt.Errorf("list goals: %w", err)
	}
	working, err := keeperWorkTasks(ctx, s)
	if err != nil {
		return nil, err
	}
	var out []store.Goal
	for _, g := range goals {
		if g.Status == store.GoalLanded {
			continue
		}
		tasks, err := s.GoalTasks(ctx, g.ID)
		if err != nil {
			return nil, fmt.Errorf("list the tasks of goal %s: %w", g.ID, err)
		}
		if slices.ContainsFunc(tasks, func(t store.Task) bool {
			// A task whose publish was refused after the base moved is retried by the pass once
			// its parent landed, so its goal is watched even when no other task is unlanded.
			return store.IsPublished(t.Status) || t.Status == store.TaskVerified || working[t.ID] ||
				(t.Status == store.TaskBlocked && t.PublishBlockCause == store.PublishBlockBaseMoved)
		}) {
			out = append(out, g)
		}
	}
	return out, nil
}

// keeperWorkTasks returns the tasks with queued or running keeper work.
func keeperWorkTasks(ctx context.Context, s *store.Store) (map[string]bool, error) {
	q, err := s.CommandQueue(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, w := range q {
		// The agent and gate commands of a task's attempt are the attempt's, not keeper work: its
		// task runs.
		if w.Kind == store.CommandAgent || gatecmd.AwaitedByAttempt(w) {
			continue
		}
		out[w.TaskID] = true
	}
	return out, nil
}

// watchGoalPass is the outcome of one goal's keeper pass in a watch pass: what it did and the
// error it failed with (nil when it succeeded).
type watchGoalPass struct {
	goal    string
	actions []string
	err     error
}

// keepPassOpts are the inputs of keepPass.
type keepPassOpts struct {
	// Goals are the goals to pass over, in order.
	Goals []string
	// Who is the command name ("keep", "run") in messages and claims.
	Who string
	// TryAgent, when set, is the agent-slot hook handed to keeper.Options.TryAgent.
	TryAgent func(taskID string) (release func(), ok bool)
	// Claimer, when it names a role, is handed to keeper.Options.Claimer; the zero value
	// leaves the keeper's default.
	Claimer store.Claimer
	// Session, when set, is the opened project (pipeline and store) the pass reuses; the caller
	// keeps it open. Otherwise the pass opens one and closes it.
	Session *keepSession
	// StepOf, when set, returns the keeper.Options.Step of each goal's pass (nil for none).
	StepOf func(goal string) func(step, waitsOn string)
}

// keepPass runs one pass of command o.Who over o.Goals: a keeper pass scoped
// to each goal, printed as `mill keep <goal>` prints it, then one combined check over every
// ready branch. A goal whose pass fails is printed with what to do next and the pass goes on
// with the next goal. passes holds each goal's outcome, in the order of goals; actions is what
// the whole pass did. err (already printed) is returned only for a failure that affects every
// goal: opening the project, the hook_env preflight or the combined check, or an interrupt.
func keepPass(ctx context.Context, env Env, o keepPassOpts) (passes []watchGoalPass, actions []string, err error) {
	who := o.Who
	k := o.Session
	if k == nil {
		k, err = openKeepSession(ctx, env, who, env.Stdout)
		if err != nil {
			return nil, nil, err
		}
		defer k.s.Close()
	}
	kc := *k
	kc.ko.TryAgent = o.TryAgent
	if o.Claimer != (store.Claimer{}) {
		kc.ko.Claimer = o.Claimer
	}
	k = &kc
	var all *keeper.Result // nil until a goal's pass succeeded
	results := map[string]*keeper.Result{}
	for _, g := range o.Goals {
		fmt.Fprintf(env.Stdout, "\nGoal %s:\n", g)
		if o.StepOf != nil {
			k.ko.Step = o.StepOf(g)
		}
		r, err := k.pass(ctx, g)
		hint := ""
		if err == nil {
			empty, blocked := printKeeperSections(env.Stdout, &r)
			if empty {
				fmt.Fprintln(env.Stdout, "Nothing to do.")
			}
			if blocked {
				fmt.Fprintln(env.Stdout, "\nNext: inspect blocked tasks with `mill task show <id>`.")
			}
			hint, err = k.prHint(ctx, &r)
		}
		if err != nil {
			if ctx.Err() != nil {
				fmt.Fprintf(env.Stderr, "mill %s: %s: %v\n", who, g, err)
				return passes, keepActions(k.cfg, all, nil), err
			}
			fmt.Fprintf(env.Stderr, "mill %s: %s: %v; the watch goes on with the other goals; fix the cause or run `mill %s %s`\n", who, g, err, who, g)
			passes = append(passes, watchGoalPass{goal: g, err: err})
			continue
		}
		if hint != "" {
			fmt.Fprintln(env.Stdout, hint)
		}
		results[g] = &r
		passes = append(passes, watchGoalPass{goal: g})
		if all == nil {
			all = &keeper.Result{}
		}
		addKeeperResult(all, r)
	}
	c, err := k.combined(ctx, false)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill %s: combined check: %v\n", who, err)
		return passes, keepActions(k.cfg, all, nil), err
	}
	fmt.Fprintln(env.Stdout)
	printKeepTail(env.Stdout, c, false, false)
	for i, p := range passes {
		passes[i].actions = keepActions(k.cfg, results[p.goal], &c)
	}
	return passes, keepActions(k.cfg, all, &c), nil
}

// addKeeperResult adds what keeper pass r did to all, as far as keepActions counts it.
func addKeeperResult(all *keeper.Result, r keeper.Result) {
	all.CI = append(all.CI, r.CI...)
	all.CIReruns = append(all.CIReruns, r.CIReruns...)
	all.Sync.CI = append(all.Sync.CI, r.Sync.CI...)
	all.Sync.Restacked = append(all.Sync.Restacked, r.Sync.Restacked...)
	all.Rebased = append(all.Rebased, r.Rebased...)
	all.ResolvedRerere = append(all.ResolvedRerere, r.ResolvedRerere...)
	all.ResolvedAgent = append(all.ResolvedAgent, r.ResolvedAgent...)
	all.Fixed = append(all.Fixed, r.Fixed...)
	all.Republished = append(all.Republished, r.Republished...)
	all.Sync.Republished = append(all.Sync.Republished, r.Sync.Republished...)
	all.Queue.Published = append(all.Queue.Published, r.Queue.Published...)
}

// drainCommand runs the queued keeper work of kw on one goroutine until ctx ends or stop is
// called, one item at a time and only while may (when set) allows it: a ci-fix item, which runs an agent, only with one of slots taken
// for it. With nothing to claim, or no free slot, it polls again every env.SchedulerPoll
// (scheduler.DefaultPollInterval when unset). An item ends done when its run returned nil and
// failed with the error otherwise; one whose run was interrupted stays running, so a later
// watch or run takes it up again. A failure to read or write the queue is printed and retried.
// stop waits for the goroutine to end.
func drainCommand(ctx context.Context, env Env, s *store.Store, kw *runCommand, slots *scheduler.AgentSlots, may func() bool) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	if kw.gates == nil {
		kw.gates = drainGateDeps(env, s, kw)
	}
	poll := env.SchedulerPoll
	if poll <= 0 {
		poll = scheduler.DefaultPollInterval
	}
	wait := func() bool {
		t := time.NewTimer(poll)
		defer t.Stop()
		select {
		case <-t.C:
			return true
		case <-ctx.Done():
			return false
		}
	}
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			if may != nil && !may() {
				if !wait() {
					return
				}
				continue
			}
			ran, err := drainOne(ctx, env, s, kw, slots)
			if err != nil && ctx.Err() == nil {
				fmt.Fprintf(env.Stderr, "mill keep: %v; the keeper work worker tries again\n", err)
			}
			if !ran && !wait() {
				return
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// drainOne claims and runs one item of kw's queue; ran is false when it claimed none.
func drainOne(ctx context.Context, env Env, s *store.Store, kw *runCommand, slots *scheduler.AgentSlots) (ran bool, err error) {
	if kw.gates != nil {
		if ran, err := drainGate(ctx, env, s, kw); ran || err != nil {
			return ran, err
		}
	}
	// Taken before the claim, whose kind is not known yet; a gate item gives it back.
	release, ok := slots.TryTake()
	if !ok {
		return false, nil
	}
	held := true
	defer func() {
		if held {
			release()
		}
	}()
	w, ok, err := kw.Claim(ctx)
	if err != nil || !ok {
		if err != nil {
			err = fmt.Errorf("claim keeper work: %w", err)
		}
		return false, err
	}
	if w.Kind != store.CommandCIFix {
		release()
		held = false
	}
	fmt.Fprintf(env.Stdout, "%s: keeper %s started (%s)\n", w.TaskID, w.Kind, w.Reason)
	done, runErr := scheduler.RunCommand(ctx, kw, w)
	if runErr != nil && ctx.Err() != nil {
		fmt.Fprintf(env.Stdout, "%s: keeper %s interrupted; a later watch or run takes it up again\n", w.TaskID, w.Kind)
		return true, nil
	}
	state, outcome := store.CommandDone, done
	if runErr != nil {
		state, outcome = store.CommandFailed, runErr.Error()
	}
	if err := s.FinishCommand(context.WithoutCancel(ctx), w.ID, state, outcome, "", env.now()); err != nil {
		return true, err
	}
	if runErr != nil {
		fmt.Fprintf(env.Stdout, "%s: keeper %s failed: %v\n", w.TaskID, w.Kind, runErr)
	} else {
		fmt.Fprintf(env.Stdout, "%s: keeper %s done\n", w.TaskID, w.Kind)
	}
	return true, nil
}

// drainGateDeps returns the deps the drain worker of kw runs gate commands with; the gate host
// is selected at the first one.
func drainGateDeps(env Env, s *store.Store, kw *runCommand) func() (gatecmd.Deps, error) {
	var gateHost struct {
		once sync.Once
		h    host.Host
		err  error
	}
	return func() (gatecmd.Deps, error) {
		o := kw.opts()
		gateHost.once.Do(func() { gateHost.h, gateHost.err = selectGateHost(env, o.Paths, o.Cfg) })
		if gateHost.err != nil {
			return gatecmd.Deps{}, fmt.Errorf("select the host of the gate: %w; check host.kind in the config", gateHost.err)
		}
		return gatecmd.Deps{Store: s, Config: env.liveConfig, Paths: o.Paths, Host: gateHost.h, Now: env.now, Log: env.Stdout}, nil
	}
}

// drainGate claims and runs one queued gate command of kw's queue with a gate slot held for
// it (store.KeeperGatePriority: the passes queue gates of verified or published tasks). ran
// is false when it claimed none, or no gate slot was free and the command went back to the
// queue. gatecmd.RunQueued ends the command itself; one it could not run ends failed.
func drainGate(ctx context.Context, env Env, s *store.Store, kw *runCommand) (ran bool, err error) {
	w, ok, err := s.ClaimCommand(ctx, kw.claimer, env.now(), store.ClaimFilter{Kinds: []string{store.CommandGate}})
	if err != nil || !ok {
		if err != nil {
			err = fmt.Errorf("claim a gate command: %w", err)
		}
		return false, err
	}
	release, ok, err := s.TryGateSlot(ctx, store.GateHolder{TaskID: w.TaskID, PID: os.Getpid(), Priority: store.KeeperGatePriority}, max(kw.opts().MaxParallelGates, 1))
	if err != nil || !ok {
		if rerr := s.RequeueCommand(context.WithoutCancel(ctx), w.ID); rerr != nil {
			return false, errors.Join(err, fmt.Errorf("queue gate command %d again: %w", w.ID, rerr))
		}
		if err != nil {
			err = fmt.Errorf("take a gate slot for gate command %d: %w", w.ID, err)
		}
		return false, err
	}
	defer func() { err = errors.Join(err, release()) }()
	fmt.Fprintf(env.Stdout, "%s: gate command %d started (%s)\n", w.TaskID, w.ID, w.Reason)
	defer kw.endedGate(ctx, w)
	d, err := kw.gates()
	var o gatecmd.Outcome
	if err == nil {
		o, err = gatecmd.RunQueued(ctx, d, w)
	}
	if err != nil {
		if ctx.Err() != nil {
			fmt.Fprintf(env.Stdout, "%s: gate command %d interrupted; a later watch or run takes it up again\n", w.TaskID, w.ID)
			return true, nil
		}
		fmt.Fprintf(env.Stdout, "%s: gate command %d failed: %v\n", w.TaskID, w.ID, err)
		return true, s.FinishCommand(context.WithoutCancel(ctx), w.ID, store.CommandFailed, err.Error(), "", env.now())
	}
	fmt.Fprintf(env.Stdout, "%s: gate command %d %s: %s\n", w.TaskID, w.ID, o.Status, o.Reason)
	return true, nil
}
