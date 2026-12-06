package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/approvalq"
	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/price"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/store"
)

// lockedWriter makes whole-line writes from several goroutines safe.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

const runUsage = "mill run [<goal>] [--retry-blocked] [--wait-on-limit] [--host auto|exec|herdr|tmux] [--no-watch]"

func runRun(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "run")
	retry := fs.Bool("retry-blocked", false, "put blocked and failed tasks back to pending first")
	waitLimit := fs.Bool("wait-on-limit", false, "when a usage limit is reached, wait for it to reset and continue")
	hostFlag := hostFlagVar(fs)
	noWatch := fs.Bool("no-watch", false, "exit after the summary instead of watching a published goal until it lands")
	var id string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		id, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flagErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if id == "" && fs.NArg() == 1 {
		id = fs.Arg(0)
	} else if fs.NArg() > 0 {
		fmt.Fprintln(env.Stderr, "Usage: "+runUsage)
		return ExitUsage
	}
	if !validHostFlag(env, "run", *hostFlag) {
		return ExitUsage
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill run: %v\n", err)
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	if hookEnvPreflight(env, "run", cfg) {
		return ExitError
	}

	release, code := acquireScheduler(ctx, env, id, paths, s, cfg.Prices, cfg.Host.TmuxBin, cfg.Runner.AttemptTimeout.Duration)
	if release == nil {
		return code
	}
	defer release()

	if id != "" && env.RunWatch && cfg.WatchAfterRun && !*noWatch {
		watching, err := watchPublishedGoal(ctx, s, id)
		if err != nil {
			return fail(err)
		}
		if watching {
			fmt.Fprintf(env.Stdout, "Goal %s is published; watching it until it lands.\n", id)
			return watchUntilLanded(ctx, env, s, id, cfg.WatchInterval.Duration)
		}
	}

	out := &lockedWriter{w: env.Stdout}
	p, err := newPipeline(env, "run", paths, cfg, *hostFlag, s, out)
	if err != nil {
		return fail(err)
	}
	// Agents run up to max_parallel at once; their gates take turns in max_parallel_gates slots
	// and hold no agent slot. At most max_in_flight tasks are started and unfinished.
	p.MaxParallelGates = cfg.MaxParallelGates
	// The scheduler holds each task's claim while RunTask runs; the auto-publish works under
	// the same claimer, so it takes the claim the pipeline has just finished with instead of
	// racing the scheduler for it.
	claimer := store.NewClaimer("run")
	runTask := p.Run
	if cfg.AutoPublish() {
		ap := &runPublisher{run: p.Run, worker: claimwork.Worker{Store: s, Claimer: claimer, Out: out, Cfg: cfg, Paths: paths,
			Host: p.Host, MaxParallelGates: cfg.MaxParallelGates, Who: "run", Verb: "rebased"}}
		runTask = ap.runTask
	}
	sch := &scheduler.Scheduler{Store: s, Claimer: claimer, MaxParallel: cfg.MaxParallel, MaxInFlight: cfg.MaxInFlight, RunTask: runTask, Out: out}
	res, err := sch.Run(ctx, scheduler.RunOptions{
		Options: scheduler.Options{RetryBlocked: *retry, WaitOnLimit: *waitLimit,
			// A retried task whose dependencies moved is first moved onto them, as
			// `mill task rebase` does, resolving a conflict.
			Reprepare: func(ctx context.Context, t store.Task) error {
				renv := env
				renv.Stdout = out
				return reprepareTask(ctx, renv, s, cfg, paths, &moveResolver{Pipeline: p, Out: out, Who: "run"}, t)
			},
			RepoDir: paths.Root, BaseBranch: cfg.BaseBranch, Remote: cfg.Remote},
		Goal:         id,
		PollInterval: env.SchedulerPoll,
	})
	// An expired login stops the run with every task it reached pending: print the summary,
	// then the one line saying how to log in and continue.
	var authErr *scheduler.AuthError
	if errors.As(err, &authErr) {
		err = nil
	}
	if err != nil {
		return fail(err)
	}
	if len(res.Goals) == 0 && len(res.Tasks) == 0 && authErr == nil {
		fmt.Fprintln(env.Stdout, "Nothing to run: no approved goal or queued task is ready.")
		return ExitOK
	}

	// The run may have been interrupted: the summary must still be read.
	bg := context.WithoutCancel(ctx)
	code = ExitOK
	watchGoal := ""
	for _, g := range res.Goals {
		v, err := loadGoalView(bg, s, g.GoalID)
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(env.Stdout)
		printGoalView(env.Stdout, v)
		fmt.Fprintln(env.Stdout)
		pq, err := publishedOrQueued(bg, s, g.GoalID)
		if err != nil {
			return fail(err)
		}
		if g.Status == store.GoalDone && pq {
			fmt.Fprintf(env.Stdout, "Done: all tasks are published or queued to publish (review branches review/%s/*).\n", g.GoalID)
			watchGoal = g.GoalID
			continue
		}
		if g.Status == store.GoalDone {
			fmt.Fprintf(env.Stdout, "Done: all tasks are verified, on branches mill/%s/*.\n", g.GoalID)
			continue
		}
		code = ExitNotVerified
		fmt.Fprintf(env.Stdout, "Blocked: %s\n", g.Reason)
		if authErr != nil {
			continue
		}
		if strings.HasPrefix(g.Reason, "rate limited:") {
			fmt.Fprintf(env.Stdout, "Next: after the usage limit resets, run `mill run %s --retry-blocked` (or add --wait-on-limit to wait automatically).\n", g.GoalID)
			continue
		}
		fmt.Fprintf(env.Stdout, "Next: inspect with `mill task show <id>`, fix the cause, then run `mill run %s --retry-blocked`.\n", g.GoalID)
	}
	if len(res.Tasks) > 0 {
		fmt.Fprintln(env.Stdout)
	}
	for _, t := range res.Tasks {
		line := fmt.Sprintf("task %s: %s", t.TaskID, t.Status)
		if t.Reason != "" {
			line += " (" + t.Reason + ")"
		}
		fmt.Fprintln(env.Stdout, line)
		if t.Status != store.TaskVerified {
			code = ExitNotVerified
		}
	}
	if authErr != nil {
		// The same exit code as a usage limit without --wait-on-limit.
		fmt.Fprintln(env.Stdout)
		fmt.Fprintf(env.Stdout, "%v\n", authErr)
		return ExitNotVerified
	}
	if code == ExitOK && len(res.Goals) == 1 && watchGoal != "" && env.RunWatch && cfg.WatchAfterRun && !*noWatch && ctx.Err() == nil {
		return watchUntilLanded(ctx, env, s, watchGoal, cfg.WatchInterval.Duration)
	}
	return code
}

// watchPublishedGoal reports whether goal is done, published or queued to publish, and not
// landed yet: the state in which `mill run <goal>` watches it instead of running it. An
// unknown goal is not an error here; the scheduler reports it.
func watchPublishedGoal(ctx context.Context, s *store.Store, goal string) (bool, error) {
	g, err := s.GetGoal(ctx, goal)
	if err != nil {
		var other *store.OtherRepoError
		if errors.As(err, &other) {
			return false, err
		}
		return false, nil
	}
	if g.Status != store.GoalDone {
		return false, nil
	}
	return publishedOrQueued(ctx, s, goal)
}

// watchUntilLanded runs keeper passes for goal every interval, as `mill keep <goal> --watch`
// does, until the goal lands or ctx is cancelled. The caller keeps holding the run lock.
func watchUntilLanded(ctx context.Context, env Env, s *store.Store, goal string, interval time.Duration) int {
	fmt.Fprintln(env.Stdout)
	fmt.Fprintf(env.Stdout, "Watching %s until it lands (every %s); Ctrl-C to stop.\n", goal, interval)
	stopped := func() int {
		fmt.Fprintf(env.Stdout, "Stopped watching %s; it has not landed yet. Run `mill run %s` or `mill keep %s --watch` to watch it again.\n", goal, goal, goal)
		return ExitOK
	}
	o := keepOpts{goal: goal}
	for {
		// Each pass looks git up afresh: remotes and identities may change between passes.
		code, _ := keepOnce(gitx.WithCache(ctx, gitx.NewCache()), env, o)
		if ctx.Err() != nil {
			return stopped()
		}
		if code != ExitOK {
			fmt.Fprintf(env.Stderr, "mill run: watching %s stopped: a keeper pass failed; fix the cause, then run `mill keep %s --watch`\n", goal, goal)
			return code
		}
		g, err := s.GetGoal(ctx, goal)
		if err != nil {
			if ctx.Err() != nil {
				return stopped()
			}
			fmt.Fprintf(env.Stderr, "mill run: watching %s: read the goal: %v; run `mill keep %s --watch` to keep watching it\n", goal, err, goal)
			return ExitError
		}
		if g.Status == store.GoalLanded {
			fmt.Fprintf(env.Stdout, "Landed: %s\n", goal)
			return ExitOK
		}
		if !env.keepWait(ctx, interval) || ctx.Err() != nil {
			return stopped()
		}
	}
}

// runPublisher runs a task with the pipeline and, when it ends verified, drains the approval
// queue for it (publish = "auto"): the task publishes at once when its dependencies allow it
// and otherwise stays approved and queued. Its approved dependents queued behind it are
// drained too, so a republished parent lets them follow.
type runPublisher struct {
	run    func(ctx context.Context, taskID string) (pipeline.Outcome, error)
	worker claimwork.Worker // under the scheduler's claimer, which holds the task's claim
	// mu lets one drain run at a time: drains share the claimer, so claims do not keep two
	// drains of one dependent apart.
	mu sync.Mutex
}

func (r *runPublisher) runTask(ctx context.Context, id string) (pipeline.Outcome, error) {
	out, err := r.run(ctx, id)
	if err != nil || out.Status != store.TaskVerified || ctx.Err() != nil {
		return out, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.worker
	w.OnBlocked = func(bid, reason string) {
		if bid == id {
			out.Status, out.Reason = store.TaskBlocked, reason
		}
	}
	logf := w.Logf
	ids, err := queuedDependents(ctx, w.Store, id)
	if err != nil {
		logf("%s: verified, but auto-publish could not list its dependents: %v; run `mill sync` to publish it", id, err)
		return out, nil
	}
	goal, _ := store.SplitTaskID(id)
	res, err := approvalq.Drain(ctx, approvalq.Options{Store: w.Store, Cfg: w.Cfg, Worker: &w, Goal: goal,
		TaskIDs: append([]string{id}, ids...), Out: w.Out})
	for _, p := range res.Published {
		logf("published %s as %s (draft PR)", p.TaskID, p.Ref)
	}
	for _, q := range res.Waiting {
		logf("queued %s; %s", q.TaskID, q.Reason)
	}
	if err != nil {
		logf("%s: auto-publish failed: %v; run `mill sync` to publish it", id, err)
	}
	return out, nil
}

// queuedDependents returns the approved verified tasks of id's goal that depend on id,
// directly or through other tasks.
func queuedDependents(ctx context.Context, s *store.Store, id string) ([]string, error) {
	goal, _ := store.SplitTaskID(id)
	if goal == "" {
		return nil, nil
	}
	tasks, err := s.GoalTasks(ctx, goal)
	if err != nil {
		return nil, err
	}
	deps := map[string][]string{}
	for _, t := range tasks {
		if deps[t.ID], err = s.TaskDeps(ctx, t.ID); err != nil {
			return nil, err
		}
	}
	reach := map[string]bool{id: true}
	for changed := true; changed; {
		changed = false
		for _, t := range tasks {
			if reach[t.ID] {
				continue
			}
			for _, d := range deps[t.ID] {
				if reach[d] {
					reach[t.ID], changed = true, true
					break
				}
			}
		}
	}
	var out []string
	for _, t := range tasks {
		if t.ID != id && reach[t.ID] && t.Approved && t.Status == store.TaskVerified {
			out = append(out, t.ID)
		}
	}
	return out, nil
}

// publishedOrQueued reports whether every task of goal is published (or past it) or verified
// and approved, waiting in the approval queue, and at least one is.
func publishedOrQueued(ctx context.Context, s *store.Store, goal string) (bool, error) {
	tasks, err := s.GoalTasks(ctx, goal)
	if err != nil {
		return false, err
	}
	some := false
	for _, t := range tasks {
		switch {
		case t.Status == store.TaskPublished || t.Status == store.TaskLanded ||
			(t.Status == store.TaskVerified && t.Approved):
			some = true
		case t.Status == store.TaskDropped:
		default:
			return false, nil
		}
	}
	return some, nil
}

// reprepareTask moves task t, put back to pending by --retry-blocked, onto its current base
// with the resolver (moveTaskOntoBase). A task a restack blocked (t.RestackBlockedFrom) gets
// the status it had back, a published one re-published (as `mill task rebase` does), instead
// of staying pending; when that fails it stays a restack block, so a later keep or retry tries
// again. The caller holds the task's claim.
func reprepareTask(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, rv *moveResolver, t store.Task) error {
	from := t.RestackBlockedFrom
	if from == "" {
		_, err := moveTaskOntoBase(ctx, s, cfg, paths, t, rv)
		return err
	}
	// Block it as a restack block again: a failed move then keeps it one, and the restore
	// finds it.
	if err := s.BlockRestack(ctx, t.ID, from, "run: restacking onto its current base (--retry-blocked)"); err != nil {
		return err
	}
	t, err := s.GetTask(ctx, t.ID)
	if err != nil {
		return err
	}
	mr, err := moveTaskOntoBase(ctx, s, cfg, paths, t, rv)
	var be *moveBlockedError
	if errors.As(err, &be) {
		return err
	}
	if err == nil {
		_, err = restoreRestackBlocked(ctx, env, s, cfg, paths, t, mr.Onto)
		if err == nil {
			return nil
		}
		now, gerr := s.GetTask(ctx, t.ID)
		if gerr != nil {
			return errors.Join(err, gerr)
		}
		if now.Status != store.TaskBlocked || now.Reason != t.Reason {
			return err // the restore blocked it with its own reason, or it is no longer blocked
		}
	}
	reason := fmt.Sprintf("run: rebasing onto its current base failed: %v; run `mill run --retry-blocked` to try again", err)
	if berr := s.BlockRestack(ctx, t.ID, from, reason); berr != nil {
		return errors.Join(err, berr)
	}
	return err
}

// alreadyRunningMessage says what the scheduler holding the lock (pid, limited to sc) does
// for a run asking for goal ("" for every approved goal), and what to do instead.
func alreadyRunningMessage(pid int, sc runlock.Scope, goal string) string {
	head := fmt.Sprintf("a scheduler is already running for this repository (pid %d)", pid)
	switch {
	case sc.Goal != "" && sc.Goal == goal:
		return fmt.Sprintf("%s for goal %s; it is already running this goal and picks up its new tasks, follow it with `mill watch`", head, sc.Goal)
	case sc.Goal != "" && goal != "":
		return fmt.Sprintf("%s for goal %s only; goal %s runs after it ends (or start `mill run` without a goal then, which runs every approved goal); follow it with `mill watch`", head, sc.Goal, goal)
	case sc.Goal != "":
		return fmt.Sprintf("%s for goal %s only; this run starts after it ends; follow it with `mill watch`", head, sc.Goal)
	case sc.Task != "":
		return fmt.Sprintf("%s for task %s only; other work runs after it ends; follow it with `mill watch`", head, sc.Task)
	}
	return head + "; it picks up newly approved goals and queued tasks, follow it with `mill watch`"
}

// acquireScheduler makes this process the repository's single scheduler: it takes the run
// lock, then repairs what a killed run left behind. When it fails it prints why and returns a
// nil release with the exit code; otherwise call release when the run ends. goal is the goal
// this run is limited to, "" for every approved goal; the lock records it.
func acquireScheduler(ctx context.Context, env Env, goal string, paths project.Paths, s *store.Store, prices map[string]price.Rates, tmuxBin string, attemptTimeout time.Duration) (release func(), code int) {
	lock, err := runlock.AcquireScoped(paths.RunLock, runlock.Scope{Goal: goal})
	if err != nil {
		if pid, sc, held, herr := runlock.Holder(paths.RunLock); herr == nil && held {
			fmt.Fprintf(env.Stderr, "mill run: %s\n", alreadyRunningMessage(pid, sc, goal))
		} else {
			fmt.Fprintf(env.Stderr, "mill run: %v\n", err)
		}
		return nil, ExitError
	}
	release = func() {
		if err := lock.Release(); err != nil {
			fmt.Fprintf(env.Stderr, "mill run: %v\n", err)
		}
	}
	fail := func(err error) (func(), int) {
		release()
		fmt.Fprintf(env.Stderr, "mill run: %v\n", err)
		return nil, ExitError
	}
	if err := killLeftoverWorkers(ctx, env.Stdout, s, hostWindows{runs: paths.Runs, lookPath: env.lookPath, tmuxBin: tmuxBin, attemptTimeout: attemptTimeout}); err != nil {
		return fail(err)
	}
	usage, err := interruptedUsage(ctx, env.Stdout, s, prices)
	if err != nil {
		return fail(err)
	}
	tasks, attempts, err := s.RecoverInterrupted(ctx, usage)
	if err != nil {
		return fail(err)
	}
	if tasks > 0 || attempts > 0 {
		fmt.Fprintf(env.Stdout, "recovered %d interrupted task(s) and %d running attempt(s) from a previous run\n", tasks, attempts)
	}
	return release, ExitOK
}

// hookEnvPreflight refuses a command when a hook_env variable is unset in this shell, one
// line per name, and reports whether the command must stop.
func hookEnvPreflight(env Env, cmd string, cfg config.Config) bool {
	missing := hook.MissingEnv(cfg, env.getenv)
	for _, n := range missing {
		fmt.Fprintf(env.Stderr, "mill %s: hook_env names %s, which is not set in this shell; export %s=... before running mill, or remove it from hook_env in .mill/config.toml\n", cmd, n, n)
	}
	return len(missing) > 0
}
