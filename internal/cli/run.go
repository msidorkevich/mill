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
	"github.com/msidorkevich/mill/internal/mergewatch"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/price"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/syncer"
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

	// Agents, auto-publish, keeper passes and the merge timer print from several goroutines.
	out := &lockedWriter{w: env.Stdout}
	env.Stdout = out

	release, code := acquireScheduler(ctx, env, id, paths, s, cfg.Prices, cfg.Host.TmuxBin, cfg.Runner.AttemptTimeout.Duration)
	if release == nil {
		return code
	}
	defer release()

	watch := env.RunWatch && cfg.WatchAfterRun && !*noWatch
	if watch {
		// Merges on the forge are landed from the start of the run, while tasks still run.
		stop := startMergeTimer(ctx, env, s, cfg, paths, id)
		defer stop()
	}
	rs := runScheduler{env: env, paths: paths, cfg: cfg, s: s, host: *hostFlag, waitLimit: *waitLimit}

	if id != "" && watch {
		watching, err := watchPublishedGoal(ctx, s, id)
		if err != nil {
			return fail(err)
		}
		if watching {
			fmt.Fprintf(env.Stdout, "Goal %s is published; watching it until it lands.\n", id)
			return watchUntilLanded(ctx, rs, id, cfg.WatchInterval.Duration)
		}
	}

	rs.retry = *retry
	res, err := rs.run(ctx, id)
	rs.retry = false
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
	if code == ExitOK && len(res.Goals) == 1 && watchGoal != "" && watch && ctx.Err() == nil {
		return watchUntilLanded(ctx, rs, watchGoal, cfg.WatchInterval.Duration)
	}
	return code
}

// startMergeTimer runs merge checks (mergewatch.Loop) for goal, "" for every goal, every
// merge_check_interval in a goroutine until stop is called; stop waits for it to end.
func startMergeTimer(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, goal string) (stop func()) {
	tctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		mergewatch.Loop(tctx, mergewatch.Options{Store: s, Cfg: cfg, Paths: paths, Goal: goal, Out: env.Stdout},
			cfg.MergeCheckInterval.Duration, env.mergeWait)
	}()
	return func() {
		cancel()
		<-done
	}
}

// runScheduler is the scheduler setup of `mill run`: agents, gates and, with publish =
// "auto", the auto-publish of each verified task. env.Stdout must be safe for concurrent
// writes.
type runScheduler struct {
	env              Env
	paths            project.Paths
	cfg              config.Config
	s                *store.Store
	host             string
	retry, waitLimit bool
}

// run runs goal, "" for every approved goal and queued task, as the repository's scheduler.
func (r runScheduler) run(ctx context.Context, goal string) (scheduler.RunResult, error) {
	env, paths, cfg, s, out := r.env, r.paths, r.cfg, r.s, r.env.Stdout
	p, err := newPipeline(env, "run", paths, cfg, r.host, s, out)
	if err != nil {
		return scheduler.RunResult{}, err
	}
	// Agents run up to max_parallel at once; their gates take turns in max_parallel_gates slots
	// and hold no agent slot. At most max_in_flight tasks are started and unfinished.
	p.MaxParallelGates = cfg.MaxParallelGates
	// The scheduler holds each task's claim while RunTask runs; the auto-publish works under
	// the same claimer, so it takes the claim the pipeline has just finished with instead of
	// racing the scheduler for it.
	claimer := store.NewClaimer("run")
	runTask := p.Run
	landParent := syncer.LandParent(syncer.Options{Store: s, Cfg: cfg, Paths: paths, Host: p.Host, Out: out,
		Stderr: env.Stderr, Claimer: claimer})
	if cfg.AutoPublish() {
		ap := &runPublisher{run: p.Run, worker: claimwork.Worker{Store: s, Claimer: claimer, Out: out, Cfg: cfg, Paths: paths,
			Host: p.Host, MaxParallelGates: cfg.MaxParallelGates, Who: "run", Verb: "rebased",
			LandParent: landParent}}
		runTask = ap.runTask
	}
	// A task retried after its gate failed on its starting point is first brought up to date
	// with the base branch and its gate re-run there: it starts only once the base is green.
	bc := retryBaseCheck{env: env, s: s, cfg: cfg, paths: paths, p: p, claimer: claimer, out: out, landParent: landParent}
	sch := &scheduler.Scheduler{Store: s, Claimer: claimer, MaxParallel: cfg.MaxParallel, MaxInFlight: cfg.MaxInFlight, RunTask: runTask, Out: out}
	return sch.Run(ctx, scheduler.RunOptions{
		Options: scheduler.Options{RetryBlocked: r.retry, WaitOnLimit: r.waitLimit,
			// A retried task whose dependencies moved is first moved onto them, as
			// `mill task rebase` does, resolving a conflict.
			Reprepare: func(ctx context.Context, t store.Task) error {
				return reprepareTask(ctx, env, s, cfg, paths, &moveResolver{Pipeline: p, Out: out, Who: "run"}, t)
			},
			BaseCheck: bc.check,
			RepoDir:   paths.Root, BaseBranch: cfg.BaseBranch, Remote: cfg.Remote},
		Goal:         goal,
		PollInterval: env.SchedulerPoll,
	})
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
// does, until the goal lands or ctx is cancelled. Tasks added to the goal meanwhile are run
// with rs once their dependencies are met. The caller keeps holding the run lock.
func watchUntilLanded(ctx context.Context, rs runScheduler, goal string, interval time.Duration) int {
	env, s := rs.env, rs.s
	fmt.Fprintln(env.Stdout)
	fmt.Fprintf(env.Stdout, "Watching %s until it lands (every %s); Ctrl-C to stop.\n", goal, interval)
	w := startKeepWatch(ctx, env, s, "run", rs.paths.Root, goal, "mill run "+goal)
	if w == nil {
		return ExitError
	}
	stoppedLine := func() {
		fmt.Fprintf(env.Stdout, "Stopped watching %s; it has not landed yet. Run `mill run %s` or `mill keep %s --watch` to watch it again.\n", goal, goal, goal)
	}
	// stopped ends a watch interrupted during a pass, which ended with actions and passErr.
	stopped := func(actions []string, passErr error) int {
		stoppedLine()
		return w.finish(ctx, actions, passErr, watchInterrupted, ExitOK)
	}
	// interrupted ends a watch interrupted between passes.
	interrupted := func() int {
		stoppedLine()
		if !w.stop(ctx, watchInterrupted) {
			return ExitError
		}
		return ExitOK
	}
	o := keepOpts{goal: goal}
	for {
		if !w.passStarted(ctx) {
			return ExitError
		}
		// Each pass looks git up afresh: remotes and identities may change between passes.
		code, _, actions, passErr := keepOnce(gitx.WithCache(ctx, gitx.NewCache()), env, o)
		if ctx.Err() != nil {
			return stopped(actions, passErr)
		}
		if code != ExitOK {
			fmt.Fprintf(env.Stderr, "mill run: watching %s stopped: a keeper pass failed; fix the cause, then run `mill keep %s --watch`\n", goal, goal)
			return w.finish(ctx, actions, passErr, watchPassFailed, code)
		}
		ready, err := readyPendingTasks(ctx, s, goal)
		if err != nil {
			if ctx.Err() != nil {
				return stopped(actions, nil)
			}
			fmt.Fprintf(env.Stderr, "mill run: watching %s: list its tasks: %v; run `mill run %s` to run and watch it again\n", goal, err, goal)
			return w.finish(ctx, actions, err, watchPassFailed, ExitError)
		}
		if ready {
			// The next pass follows the run of the new tasks, at a time not known yet.
			if !w.passEnded(ctx, env.now(), actions, nil, time.Time{}) {
				return ExitError
			}
			fmt.Fprintf(env.Stdout, "Goal %s has new tasks; running them.\n", goal)
			if code, again := runAddedTasks(ctx, rs, goal); !again {
				reason := watchPassFailed
				if ctx.Err() != nil {
					reason = watchInterrupted
				}
				if !w.stop(ctx, reason) {
					return ExitError
				}
				return code
			}
			if ctx.Err() != nil {
				return interrupted()
			}
			fmt.Fprintf(env.Stdout, "Watching %s until it lands (every %s); Ctrl-C to stop.\n", goal, interval)
			continue
		}
		g, err := s.GetGoal(ctx, goal)
		if err != nil {
			if ctx.Err() != nil {
				return stopped(actions, nil)
			}
			fmt.Fprintf(env.Stderr, "mill run: watching %s: read the goal: %v; run `mill keep %s --watch` to keep watching it\n", goal, err, goal)
			return w.finish(ctx, actions, err, watchPassFailed, ExitError)
		}
		if g.Status == store.GoalLanded {
			fmt.Fprintf(env.Stdout, "Landed: %s\n", goal)
			return w.finish(ctx, actions, nil, watchLanded, ExitOK)
		}
		end := env.now()
		if !w.passEnded(ctx, end, actions, nil, end.Add(interval)) {
			return ExitError
		}
		if !env.keepWait(ctx, interval) || ctx.Err() != nil {
			return interrupted()
		}
	}
}

// runAddedTasks runs the tasks added to goal while it was watched. It reports whether
// watching goes on; when not, code is the exit code of the run.
func runAddedTasks(ctx context.Context, rs runScheduler, goal string) (code int, again bool) {
	env := rs.env
	res, err := rs.run(ctx, goal)
	var authErr *scheduler.AuthError
	if errors.As(err, &authErr) {
		fmt.Fprintf(env.Stdout, "%v\n", authErr)
		return ExitNotVerified, false
	}
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill run: running the new tasks of %s failed: %v; fix the cause, then run `mill run %s`\n", goal, err, goal)
		return ExitError, false
	}
	for _, g := range res.Goals {
		if g.GoalID != goal || g.Status == store.GoalDone || ctx.Err() != nil {
			continue
		}
		fmt.Fprintf(env.Stdout, "Blocked: %s\n", g.Reason)
		fmt.Fprintf(env.Stdout, "Next: inspect with `mill task show <id>`, fix the cause, then run `mill run %s --retry-blocked`.\n", goal)
		return ExitNotVerified, false
	}
	return ExitOK, true
}

// readyPendingTasks reports whether goal has a pending task whose dependencies are all done:
// one the scheduler would start.
func readyPendingTasks(ctx context.Context, s *store.Store, goal string) (bool, error) {
	tasks, err := s.GoalTasks(ctx, goal)
	if err != nil {
		return false, err
	}
	status := map[string]string{}
	for _, t := range tasks {
		status[t.ID] = t.Status
	}
	for _, t := range tasks {
		if t.Status != store.TaskPending {
			continue
		}
		deps, err := s.TaskDeps(ctx, t.ID)
		if err != nil {
			return false, err
		}
		ready := true
		for _, d := range deps {
			if !store.Done(status[d]) {
				ready = false
			}
		}
		if ready {
			return true, nil
		}
	}
	return false, nil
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
