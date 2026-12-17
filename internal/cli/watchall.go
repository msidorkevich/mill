package cli

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/store"
)

// watchNotWatched is the stop reason of a goal's watch record when the goal leaves the watch of
// every goal without landing (it no longer has a published, verified or queued task).
const watchNotWatched = "not watched"

// watchedGoals lists the goals of the current repository that the watch of every goal keeps, in
// goal order: those not landed with at least one published, verified or queued (approved and
// verified) task.
func watchedGoals(ctx context.Context, s *store.Store) ([]store.Goal, error) {
	goals, err := s.ListGoals(ctx)
	if err != nil {
		return nil, fmt.Errorf("list goals: %w", err)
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
			return t.Status == store.TaskPublished || t.Status == store.TaskVerified
		}) {
			out = append(out, g)
		}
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
}

// keepWatchPass is keepPass without slots or a claimer over goals, for command who.
func keepWatchPass(ctx context.Context, env Env, goals []string, who string) ([]watchGoalPass, []string, error) {
	return keepPass(ctx, env, keepPassOpts{Goals: goals, Who: who})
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

// keepWatchAll runs `mill keep --watch` without a goal: a watch pass over watchedGoals every
// interval until interrupted. A goal whose pass fails does not end the watch. It records the
// watch of every goal, and one watch per watched goal holding that goal's own outcome.
func keepWatchAll(ctx context.Context, env Env, interval time.Duration) int {
	const again = "mill keep --watch"
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill keep: %v\n", err)
		return ExitError
	}
	defer s.Close()
	if pid, ok, err := runningScheduler(paths); err != nil || ok {
		return deferToScheduler(env, pid, err)
	}
	ws, err := s.KeeperWatches(ctx)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill keep: %v\n", err)
		return ExitError
	}
	if by, ok := watchedBy(ws, paths.Root); ok {
		fmt.Fprintf(env.Stdout, "already watched by mill %s (pid %d)\n", by.Command, by.PID)
		return ExitOK
	}
	if hookEnvPreflight(env, "keep", cfg) {
		return ExitError
	}
	w := startKeepWatch(ctx, env, s, "keep", paths.Root, "", again)
	if w == nil {
		return ExitError
	}
	return keepLoop(ctx, env, paths, cfg, s, w, interval)
}

// keepLoop is the loop of `mill run` with task starts disabled (runScheduler.noStarts): every
// interval a keeper pass over watchedGoals, with the resolvers and fixers it starts sharing
// max_parallel agent slots. No agent implements or verifies a pending task. w is the record of
// the watch of every goal; the loop stops it.
func keepLoop(ctx context.Context, env Env, paths project.Paths, cfg config.Config, s *store.Store, w *keepWatch, interval time.Duration) int {
	out := &lockedWriter{w: env.Stdout}
	env.Stdout = out
	env.liveConfig = newLiveConfig(env, paths.Config, cfg)
	step := &runKeeperStep{env: env, s: s, cfg: cfg, paths: paths, claimer: store.NewClaimer("keep"), who: "keep", verbatim: true}
	if err := step.start(scheduler.NewAgentSlots(cfg.MaxParallel)); err != nil {
		w.stop(ctx, watchPassFailed)
		fmt.Fprintf(env.Stderr, "mill keep: %v; fix the cause and run `mill keep --watch` again\n", err)
		return ExitError
	}
	rs := runScheduler{env: env, paths: paths, cfg: cfg, s: s, live: env.liveConfig, keep: step,
		noStarts: true, all: w, again: "mill keep --watch"}
	return runLoop(ctx, rs, "", interval, nil)
}

// watchedBy returns a live watch in ws that covers every watched goal of the repository at
// root: a watch of every goal of root, or a `mill run` watch of root (mill run watches every
// unlanded goal of its repository). Another `mill keep --watch` there would only repeat it.
func watchedBy(ws []store.KeeperWatch, root string) (store.KeeperWatch, bool) {
	for _, w := range ws {
		if w.Live && w.RepoRoot == root && w.GoalID == "" {
			return w, true
		}
	}
	for _, w := range ws {
		if w.Live && w.RepoRoot == root && w.Command == "run" {
			return w, true
		}
	}
	return store.KeeperWatch{}, false
}

// watchTakenOver is the stop reason of a `mill keep --watch` that a starting scheduler took over.
const watchTakenOver = "scheduler took over"

// runningScheduler returns the pid of the scheduler (`mill run`, the holder of the run lock)
// running in the repository of paths, and whether one runs. While it runs it is the
// repository's watcher: it drains the approval queue and keeps every unlanded goal, so a
// `mill keep --watch` there would race it for the same tasks. A run lock held for one task
// (`mill task run`) watches nothing and does not count.
func runningScheduler(paths project.Paths) (int, bool, error) {
	pid, sc, held, err := runlock.Holder(paths.RunLock)
	if err != nil {
		return 0, false, fmt.Errorf("check whether mill run watches this repository: %w; retry, or check who holds %s", err, paths.RunLock)
	}
	return pid, held && sc.Task == "", nil
}

// deferToScheduler ends a `mill keep --watch` that does not start: the scheduler pid watches
// the repository, or err says why that could not be checked (a check that cannot decide fails).
func deferToScheduler(env Env, pid int, err error) int {
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill keep: %v\n", err)
		return ExitError
	}
	fmt.Fprintf(env.Stdout, "already watched by mill run (pid %d)\n", pid)
	return ExitOK
}

// schedulerTookOver checks, before a pass of a running `mill keep --watch`, whether a
// scheduler started in the repository of paths since. When one did (or the check failed) it
// prints one line saying so, stops the watch w and the goals' watches, and returns true with
// the exit code.
func schedulerTookOver(ctx context.Context, env Env, paths project.Paths, w *keepWatch, perGoal map[string]*keepWatch) (bool, int) {
	pid, ok, err := runningScheduler(paths)
	if err == nil && !ok {
		return false, ExitOK
	}
	reason, code := watchTakenOver, ExitOK
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill keep: %v; the watch stopped, run `mill keep --watch` again\n", err)
		reason, code = watchPassFailed, ExitError
	} else {
		fmt.Fprintf(env.Stdout, "mill run (pid %d) took over the watch of this repository; mill keep --watch stops\n", pid)
	}
	for _, g := range slices.Sorted(maps.Keys(perGoal)) {
		if !perGoal[g].stop(ctx, reason) {
			code = ExitError
		}
	}
	if !w.stop(ctx, reason) {
		return true, ExitError
	}
	return true, code
}

// finishStop stops the watch w and the goals' watches as interrupted after a finished pass.
func finishStop(ctx context.Context, w *keepWatch, perGoal map[string]*keepWatch) int {
	code := ExitOK
	for _, g := range slices.Sorted(maps.Keys(perGoal)) {
		if !perGoal[g].stop(ctx, watchInterrupted) {
			code = ExitError
		}
	}
	if !w.stop(ctx, watchInterrupted) {
		return ExitError
	}
	return code
}
