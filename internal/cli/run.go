package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/approvalq"
	"github.com/msidorkevich/mill/internal/awake"
	"github.com/msidorkevich/mill/internal/blockclear"
	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/joinrun"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/launchagent"
	"github.com/msidorkevich/mill/internal/liveconfig"
	"github.com/msidorkevich/mill/internal/mergewatch"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/power"
	"github.com/msidorkevich/mill/internal/price"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/reach"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/sleepwatch"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/syncer"
	"github.com/msidorkevich/mill/internal/taskmove"
)

// The run's sleep assertion (awake.Holder) is imported with the block-clear reports so the
// import list matches the run's restart-at-login and awake changes.
var _ *awake.Holder

// lockedWriter makes whole-line writes from several goroutines safe.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
	// now, when set, stamps each Write into last (the run's stall report reads it).
	now  func() time.Time
	last time.Time
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.now != nil {
		l.last = l.now()
	}
	return l.w.Write(p)
}

// writeQuiet writes p without counting it as progress.
func (l *lockedWriter) writeQuiet(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// lastWrite returns the time of the last counted write (the start time before any).
func (l *lockedWriter) lastWrite() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.last
}

const runUsage = "mill run [<goal>] [--retry-blocked] [--wait-on-limit] [--host auto|exec|herdr|tmux] [--no-watch]"

func runRun(ctx context.Context, env Env, args []string) (code int) {
	fs := newFlags(env, "run")
	retry := fs.Bool("retry-blocked", false, "put blocked and failed tasks back to pending first")
	waitLimit := fs.Bool("wait-on-limit", false, "when a usage limit is reached, wait for it to reset and continue")
	hostFlag := hostFlagVar(fs)
	noWatch := fs.Bool("no-watch", false, "exit after the summary instead of watching the published goals until they land")
	// The hidden marker of the detached child of --retry-blocked (startDetachedRetry) is taken
	// out before parsing, so the flag help never lists it.
	all := len(args)
	args = slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == foregroundFlag })
	foreground := len(args) != all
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
	// The restart-at-login agent starts as soon as `mill run` loads it, while that run holds the
	// lock: it then has nothing to restart and must not hand its --retry-blocked to the run.
	if env.getenv(restartAtLoginEnv) != "" {
		pid, _, held, err := runlock.Holder(paths.RunLock)
		if err != nil {
			return fail(fmt.Errorf("restart at login: probing the run lock failed: %v; run `mill run --retry-blocked` by hand", err))
		}
		if held {
			fmt.Fprintf(env.Stdout, "mill run: restart at login: a run of this repository is live (pid %d); nothing to restart\n", pid)
			return ExitOK
		}
	}

	// Agents, auto-publish, keeper passes and the merge timer print from several goroutines.
	out := &lockedWriter{w: env.Stdout, now: env.now, last: env.now()}
	env.Stdout = out
	// A config change applies to the task attempts started after it (newLiveConfig); the
	// battery limits apply to each read of it (batteryLimited).
	live, reloader := newLiveConfigReloader(env, paths.Config, cfg)
	env.liveConfig, env.battery = batteryLimited(env, live)

	if *retry {
		// A running scheduler that covers the goal takes the retry up itself.
		if handled, code := requestRetryWhileHeld(ctx, env, s, paths, id); handled {
			return code
		}
		// With no live run, the retry of one goal runs detached from the caller.
		if start := env.starter(); start != nil && id != "" && !foreground {
			return startDetachedRetry(ctx, env, s, paths, id, fs, start)
		}
	} else if id != "" {
		// A running run limited to other goals takes this goal into its run.
		o, err := joinrun.Request(ctx, s, paths, id)
		if err != nil {
			return fail(err)
		}
		switch o.Kind {
		case joinrun.Requested:
			fmt.Fprintln(env.Stdout, joinrun.RequestedLine(o, id))
			return ExitOK
		case joinrun.Refused:
			return fail(errors.New(o.Reason))
		case joinrun.Ending:
			return fail(errors.New(joinrun.EndingLine(o, id)))
		}
		// Free, Covered and TaskHeld: acquireScheduler takes the lock or says what holds it.
	}
	release, lock, code := acquireScheduler(ctx, env, id, paths, s, cfg.Prices, cfg.Host.TmuxBin, cfg.Runner.AttemptTimeout.Duration)
	if release == nil {
		return code
	}
	defer release()
	// Stopped before release, so the check never marks a lock this run no longer holds.
	defer startStaleCheck(ctx, env, lock, reloader)()
	defer startStallReport(ctx, env, s, out)()
	// The run holds the sleep assertion while agents, gates or keeper steps run. Closing it on
	// any exit (an error, a signal ending ctx) stops caffeinate whatever is still held.
	holder := newRunAwake(env)
	defer func() {
		// A failed stop was printed by the holder's Report.
		if err := holder.Close(); err != nil && code == ExitOK {
			code = ExitError
		}
	}()
	// The goals this run acts on: recorded as started (or retried) now, and as killed when a
	// signal ends the run. Goals joined to the run are added as it takes them.
	scope := &runScope{env: env, s: s, lock: lock, goal: id, acting: runOpsGoals(ctx, env, s, "run", id, unfinishedWork)}
	if *retry {
		recordRunOps(ctx, env, s, "run", store.OpRetry, runOpsGoals(ctx, env, s, "run", id, retryWork(id)))
	} else {
		recordRunOps(ctx, env, s, "run", store.OpRunStart, scope.acting)
	}
	defer func() { recordKilled(ctx, env, s, "run", scope.acting) }()
	defer printSignalStop(ctx, env)
	if err := scope.start(ctx); err != nil {
		return fail(err)
	}
	// Runs before the lock is released: no request is left open for this run.
	defer scope.abandon(ctx)
	// With restart_at_login on macOS, a launchd agent restarts the repository's unfinished goals
	// at login; it is removed once they have all landed.
	if agent, ok := restartAgent(env, paths, cfg); ok {
		syncRestartAgent(ctx, env, s, agent)
		defer func() {
			if !removeLandedRestartAgent(context.WithoutCancel(ctx), env, s, agent) && code == ExitOK {
				code = ExitError
			}
		}()
	}

	// The run watches the goals it covers from its start: its record is live while the process
	// lives, the merge timer records its checks as passes, and the run's loop keeps it once the work is done.
	again := "mill run"
	if id != "" {
		again += " " + id
	}
	rec := startKeepWatch(ctx, env, s, "run", paths.Root, id, again)
	if rec == nil {
		return ExitError
	}
	record := &runRecord{keepWatch: rec}
	defer record.end(ctx)

	watch := env.RunWatch && cfg.WatchAfterRun && !*noWatch
	// A run that does not keep its goals ends with its work: the scheduler closes it to goal
	// requests before it returns. Otherwise the run's loop does.
	rs := runScheduler{env: env, paths: paths, cfg: cfg, s: s, host: *hostFlag, waitLimit: *waitLimit, record: record, live: env.liveConfig,
		scope: scope, closing: !watch, awake: holder}
	own := func(rs runScheduler) (int, bool) {
		rs.retry = *retry
		return runOwnWork(ctx, rs, id)
	}
	if !watch {
		code, _ := own(rs)
		return code
	}
	if id != "" {
		published, err := watchPublishedGoal(ctx, s, id)
		if err != nil {
			return fail(err)
		}
		if published {
			own = nil // nothing to run: the loop keeps the goal
		}
	}
	// From the start of the run to its end, while tasks run and after, each merge check lands the
	// merges of every goal and is followed by the keeper pass of every goal with unlanded work
	// (step): a dependent queued behind a parent that landed publishes, and published tasks are
	// restacked and re-published.
	step := &runKeeperStep{env: env, s: s, cfg: cfg, paths: paths, host: *hostFlag, claimer: store.NewClaimer("run-sync"), awake: holder}
	// Every agent of the run starts through one desk: its scheduler starts the queued attempts
	// while it runs, and a worker of the run's own (drainAgents) otherwise. Both end after the
	// keeper passes, which wait for attempts.
	desk := agentcmd.NewDesk()
	defer desk.Close(errors.New("the run has ended"))
	if err := step.start(scheduler.NewAgentSlots(cfg.MaxParallel), desk); err != nil {
		return fail(err)
	}
	defer drainAgents(ctx, env, s, desk, step.slots, step.mayDrain, step.resumeDrained)()
	rs.keep = step
	// The keeper passes record their step on the run's record (of its goal, or of every goal).
	step.setWatch(id, rec)
	stop := startMergeTimer(ctx, env, s, cfg, paths, "", rec, step)
	defer stop()
	// CI is polled and green PRs marked ready on a loop of their own, so a long combined check
	// or gate wait of the merge tick's keeper pass never delays them.
	stopCI := startCIPoll(ctx, env, s, cfg, paths, step.claimer)
	defer stopCI()
	return runLoop(ctx, rs, id, cfg.WatchInterval.Duration, own)
}

// runOwnWork runs the work a run of goal id ("" for every goal) was started for and prints its
// summary. goOn is false when the run failed or the login expired.
func runOwnWork(ctx context.Context, rs runScheduler, id string) (code int, goOn bool) {
	env, s := rs.env, rs.s
	fail := func(err error) (int, bool) {
		fmt.Fprintf(env.Stderr, "mill run: %v\n", err)
		return ExitError, false
	}
	res, err := rs.run(ctx, id)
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
		return ExitOK, true
	}

	// The run may have been interrupted: the summary must still be read.
	bg := context.WithoutCancel(ctx)
	code = ExitOK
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
		if id != "" && !rs.retry && !g.Started {
			stop, err := scheduler.NothingToRun(bg, s, g.GoalID)
			if err != nil {
				return fail(fmt.Errorf("find out why the run started no task of goal %s: %w; see `mill goal show %s`", g.GoalID, err, g.GoalID))
			}
			if stop != nil {
				fmt.Fprintln(env.Stdout, stop.Line(fmt.Sprintf("retry it with `mill task retry %s`", stop.TaskID)))
			}
		}
		if err := printBlockedNext(bg, env, s, g.GoalID); err != nil {
			return fail(err)
		}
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
		return ExitNotVerified, false
	}
	return code, true
}

// unfinishedWork reports whether tasks hold work not done yet: a task neither landed nor
// dropped.
func unfinishedWork(tasks []store.Task) bool {
	return slices.ContainsFunc(tasks, func(t store.Task) bool { return !store.Finished(t.Status) })
}

// retryWork is the test of the goals `mill run [goal] --retry-blocked` retries: the named
// goal, or with no goal every goal with a blocked or failed task that is not held (a rejected
// task and the tasks it holds wait for `mill review reopen`, not a retry).
func retryWork(goal string) func([]store.Task) bool {
	return func(tasks []store.Task) bool {
		return goal != "" || slices.ContainsFunc(tasks, func(t store.Task) bool {
			return (t.Status == store.TaskBlocked || t.Status == store.TaskFailed) && t.HeldBy == ""
		})
	}
}

// printBlockedNext says what to do about blocked goal goalID: `mill run <goal> --retry-blocked`
// for its blocked and failed tasks, and `mill review reopen <id>` for each rejected task, which
// --retry-blocked leaves as it is along with the tasks it holds.
func printBlockedNext(ctx context.Context, env Env, s *store.Store, goalID string) error {
	tasks, err := s.GoalTasks(ctx, goalID)
	if err != nil {
		return fmt.Errorf("list the tasks of goal %s to say what to do next: %w; see `mill goal show %s`", goalID, err, goalID)
	}
	var rejected []string
	retry := false
	for _, t := range tasks {
		switch {
		case t.Status == store.TaskBlocked && t.HeldBy == t.ID:
			rejected = append(rejected, t.ID)
		case t.HeldBy == "" && (t.Status == store.TaskBlocked || t.Status == store.TaskFailed):
			retry = true
		}
	}
	if retry || len(rejected) == 0 {
		fmt.Fprintf(env.Stdout, "Next: inspect with `mill task show <id>`, fix the cause, then run `mill run %s --retry-blocked`.\n", goalID)
	}
	for _, id := range rejected {
		fmt.Fprintf(env.Stdout, "Next: %s was rejected; once that is addressed, run `mill review reopen %s` (--retry-blocked leaves it and the tasks it holds as they are).\n", id, id)
	}
	return nil
}

// runOpsGoals lists the goals of the repository, only goal when it is set, whose tasks pass
// want, for the operator actions of command. It lists nothing when mill itself runs the
// command (origin auto); a failure is printed on stderr and lists nothing.
func runOpsGoals(ctx context.Context, env Env, s *store.Store, command, goal string, want func([]store.Task) bool) []string {
	if opsOrigin(env) == store.OpOriginAuto {
		return nil
	}
	goals, err := s.ListGoals(ctx)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill %s: list the goals to record the intervention: %v; it is not recorded, the command still runs\n", command, err)
		return nil
	}
	var out []string
	for _, g := range goals {
		if goal != "" && g.ID != goal {
			continue
		}
		tasks, err := s.GoalTasks(ctx, g.ID)
		if err != nil {
			fmt.Fprintf(env.Stderr, "mill %s: list the tasks of goal %s to record the intervention: %v; it is not recorded, the command still runs\n", command, g.ID, err)
			continue
		}
		if want(tasks) {
			out = append(out, g.ID)
		}
	}
	return out
}

// recordRunOps records action for each of goals, printing a failure on stderr under command.
func recordRunOps(ctx context.Context, env Env, s *store.Store, command, action string, goals []string) {
	if err := recordOps(ctx, env, s, action, goals, "", ""); err != nil {
		fmt.Fprintf(env.Stderr, "mill %s: %v\n", command, err)
	}
}

// printSignalStop prints, to the run's output (its log), which signal stopped the run when ctx
// was cancelled with a SignalError cause.
func printSignalStop(ctx context.Context, env Env) {
	var sig SignalError
	if ctx.Err() == nil || !errors.As(context.Cause(ctx), &sig) {
		return
	}
	fmt.Fprintf(env.Stdout, "run stopped by %s; interrupted attempts start again on the next run, uncounted\n", signalName(sig.Signal))
}

// bothLocks locks its first lock, then its second; it unlocks them in the reverse order.
type bothLocks [2]sync.Locker

func (b bothLocks) Lock() {
	b[0].Lock()
	b[1].Lock()
}

func (b bothLocks) Unlock() {
	b[1].Unlock()
	b[0].Unlock()
}

// recordKilled records that a signal ended command's work on goals: it records only when ctx
// was cancelled (cmd/mill cancels it on SIGINT and SIGTERM only), without that cancellation.
func recordKilled(ctx context.Context, env Env, s *store.Store, command string, goals []string) {
	if ctx.Err() == nil {
		return
	}
	recordRunOps(context.WithoutCancel(ctx), env, s, command, store.OpKilled, goals)
}

// startMergeTimer runs merge checks (mergewatch.Loop) for goal, "" for every goal, every
// merge_check_interval in a goroutine until stop is called; stop waits for it and for the
// keeper pass it started to end. step.afterCheck runs after every check
// (mergewatch.Options.AfterCheck): it starts the keeper pass on a goroutine of its own and
// returns at once, so the next check and its landing are never late for a pass. After each
// check the timer also retries the tasks held for a flaky gate whose fix landed
// (step.retryHolds). Each finished check is recorded as a pass of rec (nil records none) with
// the next check due one interval later, and so is each keeper pass the checks start, with what
// it did, when it ends. It returns at once; the loop's first passSince waits for the first check
// to end and start its keeper pass (step.firstCheck), so it finds that pass instead of racing it.
func startMergeTimer(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, goal string, rec *keepWatch,
	step *runKeeperStep) (stop func()) {
	tctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	first := make(chan struct{}) // closed once the first check was recorded
	var firstOnce sync.Once
	wait := env.mergeWait
	if wait == nil {
		wait = mergewatch.Wait
	}
	var recMu sync.Mutex // orders the records of the checks and of the passes
	var next time.Time   // when the next check is due, as last recorded
	if rec != nil {
		step.recordGoal = rec.goal
		step.recordPass = func(ctx context.Context, actions []string) {
			recMu.Lock()
			defer recMu.Unlock()
			if rec.passStarted(ctx) {
				rec.passEnded(ctx, env.now(), actions, nil, next)
			}
		}
	}
	var checkLock sync.Locker = &step.checks
	if env.mergeCheckLock != nil {
		checkLock = bothLocks{env.mergeCheckLock, &step.checks}
	}
	step.firstCheck, step.timerEnd = first, done
	go func() {
		defer close(done)
		mergewatch.Loop(tctx, mergewatch.Options{Store: s, Cfg: cfg, Paths: paths, Goal: goal, Out: env.Stdout, AfterCheck: step.afterCheck,
			CheckLock: checkLock},
			cfg.MergeCheckInterval.Duration, func(ctx context.Context, d time.Duration) bool {
				// A fix goal the check landed releases the tasks held for its flake.
				if err := step.retryHolds(ctx); err != nil && ctx.Err() == nil {
					fmt.Fprintf(env.Stderr, "mill run: %v; the next merge check tries again\n", err)
				}
				// Loop waits right after each check: that is when the check ended.
				if rec != nil {
					recMu.Lock()
					end := env.now()
					next = end.Add(d)
					if rec.passStarted(ctx) {
						rec.passEnded(ctx, end, []string{"merge check"}, nil, next)
					}
					recMu.Unlock()
				}
				firstOnce.Do(func() { close(first) })
				return wait(ctx, d)
			})
	}()
	return func() {
		cancel()
		<-done
		step.passing.wait() // no check starts a pass any more
	}
}

// startCIPoll runs the CI part of the keeper pass (keeper.CIPass: the CI status query, the
// ready event for green PRs, the CI fixer queued as keeper work) for every goal in a goroutine
// of its own: at once, then each merge_check_interval of the live config, waited through
// env.ciPollWait (the run's injected wait between CI poll rounds, separate from the merge
// timer's so neither consumes the other's steps), until stop is
// called; stop waits for it to end. It shares no lock with the merge timer's checks and keeper
// passes, so a long combined check or gate wait never delays it. While the repository's
// unreachable run hold is set no round runs. claimer is the run's keeper step's: CIPass claims
// with a claimer of its own derived from it.
func startCIPoll(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, claimer store.Claimer) (stop func()) {
	pctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	live := func() config.Config {
		if env.liveConfig != nil {
			return env.liveConfig()
		}
		return cfg
	}
	round := func(ctx context.Context) {
		held, err := ciPollHeld(ctx, s, paths)
		if err != nil {
			if ctx.Err() == nil {
				fmt.Fprintf(env.Stderr, "mill run: CI poll skipped: %v; the next round tries again\n", err)
			}
			return
		}
		if held {
			return
		}
		c := live()
		_, err = keeper.CIPass(ctx, keeper.Options{Store: s, Cfg: c, Config: env.liveConfig, Paths: paths, Out: env.Stdout,
			Stderr: env.Stderr, MaxParallelGates: c.MaxParallelGates, Claimer: claimer, Now: env.now, Sleep: env.FetchSleep,
			QueueWork: true})
		if err != nil && ctx.Err() == nil {
			fmt.Fprintf(env.Stderr, "mill run: CI poll failed: %v; checking again in %s\n", err, c.MergeCheckInterval.Duration)
		}
	}
	go func() {
		defer close(done)
		for {
			round(pctx)
			if pctx.Err() != nil || !env.ciPollWait(pctx, live().MergeCheckInterval.Duration) {
				return
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// ciPollHeld reports whether the run of the repository at paths is held because the agent
// provider or the origin cannot be reached (store.RunHoldUnreachable).
func ciPollHeld(ctx context.Context, s *store.Store, paths project.Paths) (bool, error) {
	h, ok, err := s.RunHold(ctx, paths.Root)
	if err != nil {
		return false, err
	}
	return ok && h.Kind == store.RunHoldUnreachable, nil
}

// combinedSleepWatch is the sleep detection of the combined checks' hold (combinedHold);
// tests replace it with one on an injected clock.
var combinedSleepWatch = sleepwatch.New

// combinedHold is keeper.Options.Hold of the combined checks of `mill run` and `mill keep`:
// held while the repository's unreachable run hold is set, and on the first check after the
// machine slept (a dark wake: the Mac woke only for a moment and may sleep again mid-check).
// It prints "combined check deferred: <reason>" to out once per hold, and again only after
// the hold cleared or its reason changed.
type combinedHold struct {
	ctx   context.Context
	s     *store.Store
	root  string
	out   io.Writer
	sleep *sleepwatch.Watch

	mu   sync.Mutex
	span *sleepwatch.Span // since the last ask; nil before the first
	said string           // the reason printed for the current hold; "" when not held
}

// newCombinedHold returns the hold of the combined checks of the repository at root, reading
// the run hold from s with ctx and printing to out.
func newCombinedHold(ctx context.Context, s *store.Store, root string, out io.Writer) *combinedHold {
	return &combinedHold{ctx: ctx, s: s, root: root, out: out, sleep: combinedSleepWatch()}
}

// hold reports whether the combined check is held and why (keeper.Options.Hold). A run hold
// that cannot be read holds the check: it cannot be told the remote is reachable.
func (h *combinedHold) hold() (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	slept := h.span != nil && h.span.Slept()
	h.span = h.sleep.Start()
	reason := ""
	rh, ok, err := h.s.RunHold(h.ctx, h.root)
	switch {
	case err != nil:
		reason = fmt.Sprintf("cannot read the run hold (%v); the next check tries again", err)
	case ok && rh.Kind == store.RunHoldUnreachable:
		reason = "unreachable: " + rh.What
	case slept:
		reason = "the machine slept since the last check (dark wake); the next check runs once it stays awake"
	}
	if reason == "" {
		h.said = ""
		return "", false
	}
	if reason != h.said {
		h.said = reason
		if h.out != nil {
			fmt.Fprintf(h.out, "combined check deferred: %s\n", reason)
		}
	}
	return reason, true
}

// runKeeperStep is the keeper step of `mill run`: from the start of the run to its end, each
// merge check is followed by a keeper pass (keepPass) over every goal
// with unlanded work (watchedGoals), whatever the run's scope and whether or not tasks run. The
// run's loop runs the pass itself (passSince) only when no merge check did since it last waited.
type runKeeperStep struct {
	env   Env
	s     *store.Store
	cfg   config.Config
	paths project.Paths
	host  string // the run's --host, "" for the config's
	// claimer is the step's own, not the scheduler's: a task the scheduler holds is busy.
	claimer store.Claimer
	// who is the command name in messages and claims; "" is "run".
	who string

	active  atomic.Bool
	passes  atomic.Int64             // the passes done
	last    map[string]watchGoalPass // the outcome of the last pass, by goal
	did     []string                 // what the last pass did over all its goals (keepActions)
	passing passLoop                 // runs the passes the merge checks start (afterCheck)
	// firstCheck is closed once the merge timer's first check ended and kicked its pass, timerEnd
	// when the timer ended; both nil without a timer (startMergeTimer sets them).
	firstCheck, timerEnd <-chan struct{}
	// recordPass, when set, records the actions of a pass a merge check started once it ended:
	// those for goal recordGoal, "" for what the pass did over all its goals.
	recordPass func(ctx context.Context, actions []string)
	recordGoal string
	mu         sync.Mutex // held by a running step; stop takes it to wait for one to end
	// p is the step's own pipeline, built by the first start: a keeper pass sets and clears its
	// Progress, which the tasks of the scheduler's pipeline read without a lock.
	p     *pipeline.Pipeline
	slots *scheduler.AgentSlots // the run's, shared with its scheduler
	// desk is the run's, shared with its scheduler: the agents of the passes are started there.
	desk *agentcmd.Desk
	// scheduling is set while a scheduler of the run runs: it starts the queued commands then,
	// and the pauses at the desk are its own. schedMu guards it and keeps it as it is while
	// resumeDrained ends a pause.
	schedMu    sync.Mutex
	scheduling bool
	said       map[string]bool // what the last step's pass reported (newKeepLines); a step repeats none of it
	// hostFails carries a pass's host failure (host.ErrHost) to the run's scheduler, which
	// holds the run while the host does not work; no pass runs while it is held.
	hostFails scheduler.KeeperHost

	holds sync.Mutex // held while the tasks whose block cleared are retried (retryHolds)
	// checks is held by the merge timer around each merge check: the end of the run takes it so
	// no check holds the claim of a task its last retry of the flaky holds needs.
	checks sync.Mutex

	watchMu sync.Mutex
	// watches are the keeper watch records a pass records its step on (setWatch), by goal; ""
	// is the record of the watch of every goal.
	watches map[string]*keepWatch

	// awake, when set, is the run's sleep assertion, held for the duration of each pass.
	awake scheduler.Awake

	// hold is the combined checks' hold (unreachable remote, dark wake), built by the first
	// pass and kept across passes so each hold is reported once.
	hold *combinedHold
}

// setWatch makes w the record the passes record the step of goal's pass on ("" for the record
// of the watch of every goal, which records the step of each goal's pass); nil records none.
func (r *runKeeperStep) setWatch(goal string, w *keepWatch) {
	r.watchMu.Lock()
	defer r.watchMu.Unlock()
	if w == nil {
		delete(r.watches, goal)
		return
	}
	if r.watches == nil {
		r.watches = map[string]*keepWatch{}
	}
	r.watches[goal] = w
}

// stepOf returns the keeper.Options.Step of goal's pass: it records the step on the record of
// goal's watch and on that of the watch of every goal, as they are when the pass starts. nil
// when neither is set.
func (r *runKeeperStep) stepOf(ctx context.Context, goal string) func(step, waitsOn string) {
	r.watchMu.Lock()
	var fns []func(step, waitsOn string)
	for _, g := range []string{goal, ""} {
		if w := r.watches[g]; w != nil {
			fns = append(fns, w.stepFunc(ctx))
		}
		if goal == "" {
			break
		}
	}
	r.watchMu.Unlock()
	if len(fns) == 0 {
		return nil
	}
	return func(step, waitsOn string) {
		for _, f := range fns {
			f(step, waitsOn)
		}
	}
}

// mayDrain reports whether the run's own workers (drainAgents, drainGates, drainCommand) run the
// queued commands, as no scheduler does.
func (r *runKeeperStep) mayDrain() bool {
	r.schedMu.Lock()
	defer r.schedMu.Unlock()
	return !r.scheduling
}

// setScheduling records that a scheduler of the run starts (on) or has ended. Its end ends
// every pause at the desk, also one that an attempt of drainAgents made after the scheduler
// last looked at it.
func (r *runKeeperStep) setScheduling(on bool) {
	r.schedMu.Lock()
	defer r.schedMu.Unlock()
	r.scheduling = on
	if !on {
		r.desk.Resume("")
	}
}

// resumeDrained ends the pause of runner as an attempt of drainAgents ends, unless a scheduler
// runs: the pause may be of a login the scheduler found expired, and it ends its run for it.
func (r *runKeeperStep) resumeDrained(runner string) {
	r.schedMu.Lock()
	defer r.schedMu.Unlock()
	if !r.scheduling {
		r.desk.Resume(runner)
	}
}

// start lets the step run with the run's agent slots and desk, on a pipeline of its own.
func (r *runKeeperStep) start(slots *scheduler.AgentSlots, desk *agentcmd.Desk) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.p == nil {
		p, err := newPipeline(r.env, r.name(), r.paths, r.cfg, r.host, r.s, r.env.Stdout)
		if err != nil {
			return fmt.Errorf("build the pipeline of the merge checks' keeper pass: %w", err)
		}
		p.Config = r.env.liveConfig
		p.MaxParallelGates = r.cfg.MaxParallelGates
		if r.env.battery != nil {
			p.GatePower = r.env.battery.gates
		}
		r.p = p
	}
	r.slots, r.desk = slots, desk
	r.active.Store(true)
	return nil
}

// name is the command the step works for.
func (r *runKeeperStep) name() string {
	if r.who == "" {
		return "run"
	}
	return r.who
}

// stop ends the step until resume, waiting for a running one to finish.
func (r *runKeeperStep) stop() {
	r.active.Store(false)
	r.mu.Lock()
	defer r.mu.Unlock()
}

// resume lets a stopped step run again.
func (r *runKeeperStep) resume() { r.active.Store(true) }

// afterCheck is run after each merge check: it starts the step on a goroutine of its own and
// returns at once. A check that comes while that goroutine runs a pass leaves it one more pass
// to run after it; any more such checks add none. ctx ends the passes not started yet.
func (r *runKeeperStep) afterCheck(ctx context.Context, _ mergewatch.Result) {
	r.passing.kick(ctx, r.checkPass)
}

// passLoop runs a pass on a goroutine of its own each time it is kicked, coalescing kicks: a
// kick while a pass runs leaves one more pass to run after it, however many come.
type passLoop struct {
	mu               sync.Mutex
	running, pending bool
	wg               sync.WaitGroup // the goroutine, while it runs
	// queued counts the passes kicked so far (a coalesced kick adds none), ended those that
	// ended or were dropped; ends is signalled when ended grows.
	queued, ended int64
	ends          *sync.Cond
}

// kick runs pass(ctx) on the loop's goroutine, at once when none runs, else after the running
// one. It returns at once. Once ctx is done no pass is started any more.
func (l *passLoop) kick(ctx context.Context, pass func(context.Context)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.running {
		if !l.pending {
			l.pending = true
			l.queued++
		}
		return
	}
	l.running = true
	l.queued++
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		for {
			pass(ctx)
			l.mu.Lock()
			l.ended++
			if !l.pending || ctx.Err() != nil {
				l.running, l.pending = false, false
				l.ended = l.queued // a pending pass dropped with ctx never runs
				l.signal()
				l.mu.Unlock()
				return
			}
			l.signal()
			l.pending = false
			l.mu.Unlock()
		}
	}()
}

// wait waits for the loop's goroutine to end; the caller makes sure no more kicks come.
func (l *passLoop) wait() { l.wg.Wait() }

// signal wakes the callers of waitQueued; the caller holds l.mu.
func (l *passLoop) signal() {
	if l.ends != nil {
		l.ends.Broadcast()
	}
}

// waitQueued waits for the passes kicked before it was called to end; it does not wait for
// those kicked after.
func (l *passLoop) waitQueued() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ends == nil {
		l.ends = sync.NewCond(&l.mu)
	}
	for target := l.queued; l.ended < target; {
		l.ends.Wait()
	}
}

// gateEnded starts a keeper pass after a gate command on a task ended, as a merge check does
// (afterCheck): the pass re-publishes a task whose re-gate passed, or records the failure and
// queues the fixer of one whose re-gate failed.
func (r *runKeeperStep) gateEnded(ctx context.Context) {
	r.passing.kick(ctx, r.checkPass)
}

// checkPass runs the pass a merge check started, unless the step is stopped, and records what
// it did (recordPass).
func (r *runKeeperStep) checkPass(ctx context.Context) {
	if !r.active.Load() {
		return
	}
	r.mu.Lock()
	if !r.active.Load() || r.hostFails.Held() {
		r.mu.Unlock()
		return
	}
	r.pass(ctx, nil)
	did := slices.Clone(r.did)
	if r.recordGoal != "" {
		did = slices.Clone(r.last[r.recordGoal].actions)
	}
	r.mu.Unlock()
	if r.recordPass == nil {
		return
	}
	if !slices.Contains(did, "checked merges") {
		did = append([]string{"merge check"}, did...) // no keeper pass went through
	}
	r.recordPass(ctx, did)
}

// withRunGates is ctx for work the run does beside its scheduler's loop: the gates under it are
// queued gate commands, which the run's scheduler or its gate worker (drainGates) runs, and its
// agents are queued at the run's desk, which the scheduler or drainAgents starts. The gate end
// never closes: ctx ends the waits for them.
func (r *runKeeperStep) withRunGates(ctx context.Context) context.Context {
	return agentcmd.WithDesk(pipeline.WithGateEnd(ctx, make(chan struct{})), r.desk)
}

// retryHolds retries the blocked tasks of the repository whose clear condition holds
// (clearBlocks), whatever the run's scope. It waits for a retry the merge timer has
// running, so the run can end without cancelling it. The gate of a retried task is a queued
// gate command, which a keeper pass that finds the task at its new head joins.
func (r *runKeeperStep) retryHolds(ctx context.Context) error {
	r.holds.Lock()
	defer r.holds.Unlock()
	return clearBlocks(r.withRunGates(ctx), r.env, r.s, r.cfg, r.paths, r.name(), r.env.Stdout)
}

// passSince makes sure a pass ended since the step had done seen passes: it waits for the merge
// timer's first check, for a running pass and for those the merge checks started and have not run yet, and runs one over goals too
// when none did. A pass a check started is never followed by one of its own that repeats it.
// It returns the outcome of the last pass, by goal, and what that pass did over all its goals.
func (r *runKeeperStep) passSince(ctx context.Context, seen int64, goals []string) (last map[string]watchGoalPass, did []string) {
	// The first pass of the loop is the first merge check's: the run's tasks and CI poll start
	// meanwhile, only this wait is held by the check.
	if r.firstCheck != nil {
		select {
		case <-r.firstCheck:
		case <-r.timerEnd: // the timer ended (ctx) before its first check ended
		}
	}
	r.passing.waitQueued()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.passes.Load() == seen {
		r.pass(ctx, goals)
	}
	return maps.Clone(r.last), slices.Clone(r.did)
}

// pass runs one keeper pass over the goals with unlanded work and those of also. A failure
// prints one line and leaves the next pass to try again. The caller holds r.mu.
func (r *runKeeperStep) pass(ctx context.Context, also []string) {
	// The pass queues its work (QueueWork), and its own gates, such as the publish gate of an
	// approved task, are queued too, as are its agents.
	ctx = r.withRunGates(ctx)
	cfg := r.env.liveConfig()
	r.p.MaxParallelGates = cfg.MaxParallelGates
	r.last = map[string]watchGoalPass{}
	r.did = nil
	defer r.passes.Add(1)
	if r.awake != nil {
		r.awake.Acquire()
		defer func() {
			// A failed stop was printed by the holder's Report, with what to do; the pass's
			// own outcome stands and the next Acquire starts caffeinate again.
			if err := r.awake.Release(); err != nil {
				return
			}
		}()
	}
	// The pass prints into buf: only what the last step did not report too is shown.
	var buf bytes.Buffer
	out := &lockedWriter{w: &buf}
	env := r.env
	env.Stdout = out
	var errs []error
	goals, err := watchedGoals(ctx, r.s)
	if err != nil {
		errs = append(errs, err)
	}
	ids := slices.Clone(also)
	for _, g := range goals {
		if !slices.Contains(ids, g.ID) {
			ids = append(ids, g.ID)
		}
	}
	if len(ids) > 0 {
		if r.hold == nil {
			// The deferral is printed straight to the run's output, once per hold.
			r.hold = newCombinedHold(context.WithoutCancel(ctx), r.s, r.paths.Root, r.env.Stdout)
		}
		k := &keepSession{paths: r.paths, cfg: cfg, s: r.s, ko: keeper.Options{Store: r.s, Cfg: cfg, Config: r.env.liveConfig, Paths: r.paths,
			Host: r.p.Host, Pipeline: r.p, Out: out, Stderr: r.env.Stderr, MaxParallelGates: cfg.MaxParallelGates,
			Sleep: r.env.FetchSleep, QueueWork: true}, hold: r.hold}
		passes, did, err := keepPass(gitx.WithCache(ctx, gitx.NewCache()), env, keepPassOpts{Goals: ids, Who: r.name(),
			// Only asks: the attempt itself takes the slot, which the pass must not hold then.
			TryAgent: func(string) (func(), bool) { return func() {}, r.slots.Free() }, Claimer: r.claimer, Session: k,
			StepOf: func(g string) func(step, waitsOn string) { return r.stepOf(ctx, g) }})
		r.did = did
		for _, g := range ids {
			r.last[g] = watchGoalPass{goal: g, err: err}
		}
		for _, ps := range passes {
			r.last[ps.goal] = ps
			if ps.err != nil {
				errs = append(errs, fmt.Errorf("goal %s: %w", ps.goal, ps.err))
			}
		}
		if err != nil {
			errs = append(errs, err)
		}
	} else if need, err := baseNeedsRefresh(ctx, r.s, r.paths.Root); err != nil {
		errs = append(errs, err)
	} else if need {
		// No keeper pass watched the base: read it here so a red state that went green
		// releases the scheduler's hold at its next poll.
		ko := keeper.Options{Store: r.s, Cfg: cfg, Config: r.env.liveConfig, Paths: r.paths,
			Host: r.p.Host, Pipeline: r.p, Out: out, Stderr: r.env.Stderr, Sleep: r.env.FetchSleep}
		if err := keeper.RefreshBase(ctx, ko); err != nil {
			errs = append(errs, err)
		}
	}
	out.mu.Lock()
	text := buf.String()
	out.mu.Unlock()
	var fresh string
	fresh, r.said = newKeepLines(text, r.said)
	if fresh != "" {
		fmt.Fprint(r.env.Stdout, fresh)
	}
	if len(errs) > 0 && ctx.Err() == nil && errors.Is(errors.Join(errs...), host.ErrHost) {
		r.hostFails.Failed(errors.Join(errs...))
	}
	if len(errs) > 0 && ctx.Err() == nil {
		msg := strings.Join(strings.Fields(errors.Join(errs...).Error()), " ")
		fmt.Fprintf(r.env.Stdout, "keeper pass after merge check failed: %s; checking again in %s\n", msg, r.cfg.MergeCheckInterval.Duration)
	}
}

// newKeepLines returns the part of text, the output of a keepPass, that is not in said, what
// the pass before it reported, and what text reports, for the next call. It compares goal by
// goal (the combined check after the goals is a block of its own): a block with nothing new is
// left out, and a new line is printed below its block's `Goal <id>:` header and its section's
// title, as keepPass prints it. A section's entry is compared with its continuation lines.
func newKeepLines(text string, said map[string]bool) (fresh string, now map[string]bool) {
	now = map[string]bool{}
	var out strings.Builder
	var block, title string // the lines the next lines belong to; block starts with its blank line
	var blockOut, titleOut bool
	// show prints part, under the headers not printed yet, when key is new in its block.
	show := func(key, part string) {
		key = block + "\x00" + key
		now[key] = true
		if said[key] {
			return
		}
		if !blockOut {
			out.WriteString(block)
			blockOut = true
		}
		if !titleOut {
			out.WriteString(title)
			titleOut = true
		}
		out.WriteString(part)
	}
	lines := strings.SplitAfter(text, "\n")
	indented := func(i int, by string) bool { return i < len(lines) && strings.HasPrefix(lines[i], by) }
	blank := "" // a blank line not printed yet: it goes with the line after it
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		switch {
		case line == "":
		case line == "\n":
			blank = line
		case blank != "" && strings.HasPrefix(line, "Goal ") && strings.HasSuffix(line, ":\n"):
			block, title, blockOut, titleOut = blank+line, "", false, true
			blank = ""
			show("", "") // a goal the last pass did not cover is shown even without lines
		case indented(i, "  "):
			entry := line
			for indented(i+1, "    ") {
				i++
				entry += lines[i]
			}
			show(title+entry, entry)
		default:
			if blank != "" && strings.HasPrefix(line, "Combined check: ") {
				block, blockOut = blank, false
				blank = ""
			}
			title, titleOut = blank+line, false
			blank = ""
			if !indented(i+1, "  ") {
				show(title, "")
			}
		}
	}
	return out.String(), now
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
	record           *runRecord // the run's own watch record, from its start; nil records none
	scope            *runScope  // the lock and goals of the run; nil runs goal alone
	// live, when set, gives the current config: each scheduler run starts with it, every task
	// attempt snapshots it and the scheduler reads its limits before each round of starts.
	live func() config.Config
	// closing makes run close a goal-limited run to goal requests before it returns, running
	// the requests that arrived meanwhile first: the run ends with its work.
	closing bool
	// keep, when set, is the run's keeper step, whose agent slots the scheduler shares.
	keep *runKeeperStep
	// afterTask, when set, is called after each task run, from several goroutines.
	afterTask func(ctx context.Context)
	// awake, when set, is the run's sleep assertion: the scheduler holds it while tasks or
	// keeper work items run (scheduler.Options.Awake).
	awake scheduler.Awake
	// ran, when set, collects the goals the scheduler runs reported: runLoop decides the exit
	// code from their final status.
	ran *ranGoals
}

// ranGoals is the set of goals a run's scheduler runs reported, in first-seen order.
type ranGoals struct {
	mu  sync.Mutex
	ids []string
}

func (r *ranGoals) add(res scheduler.RunResult) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, g := range res.Goals {
		if !slices.Contains(r.ids, g.GoalID) {
			r.ids = append(r.ids, g.GoalID)
		}
	}
}

func (r *ranGoals) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.ids)
}

// finalCode decides the exit code of a run that ended with code from the goals it ran, read
// from the store now: a blocked goal that was retried and landed in the same run does not make
// the run exit ExitNotVerified. Only ExitNotVerified is revised, and only to ExitOK when every
// goal the run reported is landed or done.
func finalCode(ctx context.Context, rs runScheduler, code int) int {
	if code != ExitNotVerified || rs.ran == nil {
		return code
	}
	ids := rs.ran.list()
	if len(ids) == 0 {
		return code
	}
	for _, id := range ids {
		g, err := rs.s.GetGoal(context.WithoutCancel(ctx), id)
		if err != nil {
			fmt.Fprintf(rs.env.Stderr, "mill run: read the final status of goal %s: %v; see `mill goal show %s`\n", id, err, id)
			return code
		}
		if g.Status != store.GoalLanded && g.Status != store.GoalDone {
			return code
		}
	}
	return ExitOK
}

// batteryGuard applies the battery limits (power.Limits of battery_mode, battery_min_level
// and the power state) to a run's live config, reading the probe at each read of it. On
// battery max_parallel and max_in_flight are capped to the decision's MaxAgents and
// max_parallel_gates to its MaxGates; below battery_min_level the decision holds new work
// (held, gates). Each change of the decision is printed once with its reason.
type batteryGuard struct {
	probe power.Probe
	raw   func() config.Config // the live config without the battery limits
	mu    sync.Mutex
	last  power.Decision
	logf  func(format string, a ...any)
}

// batteryLimited returns live with the battery limits applied to each read, and the guard
// that applies them. Its changes print to env.Stdout until setLog gives another log.
func batteryLimited(env Env, live func() config.Config) (func() config.Config, *batteryGuard) {
	out := env.Stdout
	b := &batteryGuard{probe: env.powerProbe(), raw: live, logf: func(format string, a ...any) {
		fmt.Fprintf(out, format+"\n", a...)
	}}
	return func() config.Config { return b.apply(live()) }, b
}

// setLog makes logf the log the guard prints its changes to.
func (b *batteryGuard) setLog(logf func(format string, a ...any)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.logf = logf
}

// decide reads the power state and returns the decision for cfg. A decision whose limits
// differ from the last one, or a new reason the state is unknown, is printed once. The
// guard starts with no limits, so a run on power prints nothing.
func (b *batteryGuard) decide(cfg config.Config) power.Decision {
	st, err := b.probe.State()
	d := power.Limits(cfg.BatteryMode, cfg.BatteryMinLevel, st, err)
	b.mu.Lock()
	defer b.mu.Unlock()
	changed := d.Battery != b.last.Battery || d.MaxAgents != b.last.MaxAgents || d.MaxGates != b.last.MaxGates ||
		d.Hold != b.last.Hold || (err != nil && d.Reason != b.last.Reason)
	if !changed {
		return d
	}
	b.last = d
	b.logf("battery: %s", d.Reason)
	return d
}

// apply returns cfg with the battery limits of the current power state.
func (b *batteryGuard) apply(cfg config.Config) config.Config {
	d := b.decide(cfg)
	if d.MaxAgents > 0 {
		cfg.MaxParallel = min(cfg.MaxParallel, d.MaxAgents)
		cfg.MaxInFlight = min(cfg.MaxInFlight, d.MaxAgents)
	}
	if d.MaxGates > 0 && (cfg.MaxParallelGates <= 0 || cfg.MaxParallelGates > d.MaxGates) {
		cfg.MaxParallelGates = d.MaxGates
	}
	return cfg
}

// held reports whether the battery is below battery_min_level: no new agent or gate starts.
func (b *batteryGuard) held() bool { return b.decide(b.raw()).Hold }

// agents is the agent cap the battery limits give now, or 0 when they give none.
func (b *batteryGuard) agents() int {
	d := b.decide(b.raw())
	if d.MaxAgents > 0 {
		return d.MaxAgents
	}
	return 0
}

// gates is pipeline.Pipeline.GatePower: the live gate cap, the hold and its reason.
func (b *batteryGuard) gates() (maxGates int, hold bool, reason string) {
	d := b.decide(b.raw())
	return d.MaxGates, d.Hold, d.Reason
}

// newLiveConfig returns the config of a run that reloads path when it changes (liveconfig): it
// starts as cfg and, when live keys changed, prints which apply from now on. The reloader
// prints the changes of fixed keys, which keep their old values, and a file that fails to
// load, which keeps the last good config, once per change of the file. The runners of a run
// are built once from its start config, so the settings they are built from (fixedRunnerKeys)
// are fixed for the run too: a change keeps the old values and prints one line naming them.
// env.Stdout must be safe for concurrent writes.
func newLiveConfig(env Env, path string, cfg config.Config) func() config.Config {
	live, _ := newLiveConfigReloader(env, path, cfg)
	return live
}

// newLiveConfigReloader is newLiveConfig that also returns the reloader the config is read
// through, whose UnknownKeys tells the stale check (startStaleCheck) about keys this mill
// does not know.
func newLiveConfigReloader(env Env, path string, cfg config.Config) (func() config.Config, *liveconfig.Reloader) {
	r := liveconfig.New(path, func(path string) (config.Config, error) { return loadConfig(env, path) }, cfg, nil, env.Stdout)
	var mu sync.Mutex
	prevRaw, prev := cfg, cfg
	return func() config.Config {
		mu.Lock()
		defer mu.Unlock()
		c, keys := r.Current()
		if len(keys) == 0 {
			return prev
		}
		var fixed []string
		for _, k := range fixedRunnerKeys {
			if !reflect.DeepEqual(k.get(prevRaw), k.get(c)) {
				fixed = append(fixed, k.name)
			}
		}
		prevRaw = c
		next := c
		for _, k := range fixedRunnerKeys {
			k.keep(&next, cfg)
		}
		if len(fixed) > 0 {
			fmt.Fprintf(env.Stdout, "config: %s change only after mill restarts; keeping the old values\n", strings.Join(fixed, ", "))
		}
		// Keep the changed keys whose value the run applies: a runner section whose only
		// change is a fixed setting is not reloaded.
		var live []string
		for _, key := range keys {
			if sec, ok := runnerSections[key]; ok && reflect.DeepEqual(sec(prev), sec(next)) {
				continue
			}
			live = append(live, key)
		}
		prev = next
		// The load wait of a gate reads these two keys on each poll: they apply to every gate
		// waiting or started from now, not only to attempts.
		var gates, attempts []string
		for _, key := range live {
			if key == "gate_max_load" || key == "gate_load_wait" {
				gates = append(gates, key)
			} else {
				attempts = append(attempts, key)
			}
		}
		if len(attempts) > 0 {
			fmt.Fprintf(env.Stdout, "config reloaded: %s apply to attempts started from now\n", strings.Join(attempts, ", "))
		}
		if len(gates) > 0 {
			verb := "applies"
			if len(gates) > 1 {
				verb = "apply"
			}
			fmt.Fprintf(env.Stdout, "config reloaded: %s %s to gates waiting or started from now\n", strings.Join(gates, ", "), verb)
		}
		return next
	}, r
}

// fixedRunnerKey is a runner setting the runners of a run are built from: get reads it, keep
// copies the run's start value into a reloaded config.
type fixedRunnerKey struct {
	name string
	get  func(c config.Config) any
	keep func(next *config.Config, start config.Config)
}

// fixedRunnerKeys are the runner settings that apply only after mill restarts: the runner
// kind of each role and how each runner is started. Models and attempt_timeout stay live.
var fixedRunnerKeys = []fixedRunnerKey{
	{"runner.kind", func(c config.Config) any { return c.Runner.Kind },
		func(n *config.Config, s config.Config) { n.Runner.Kind = s.Runner.Kind }},
	{"runner.roles", func(c config.Config) any { return c.Runner.Roles },
		func(n *config.Config, s config.Config) { n.Runner.Roles = s.Runner.Roles }},
	{"runner.fake_script", func(c config.Config) any { return c.Runner.FakeScript },
		func(n *config.Config, s config.Config) { n.Runner.FakeScript = s.Runner.FakeScript }},
	{"runner.claude_bin", func(c config.Config) any { return c.Runner.ClaudeBin },
		func(n *config.Config, s config.Config) { n.Runner.ClaudeBin = s.Runner.ClaudeBin }},
	{"runner.opencode.bin", func(c config.Config) any { return c.Runner.Opencode.Bin },
		func(n *config.Config, s config.Config) { n.Runner.Opencode.Bin = s.Runner.Opencode.Bin }},
	{"runner.opencode.data_dir", func(c config.Config) any { return c.Runner.Opencode.DataDir },
		func(n *config.Config, s config.Config) { n.Runner.Opencode.DataDir = s.Runner.Opencode.DataDir }},
	{"runner.codex.codex_bin", func(c config.Config) any { return c.Runner.Codex.Bin },
		func(n *config.Config, s config.Config) { n.Runner.Codex.Bin = s.Runner.Codex.Bin }},
	{"runner.codex.sandbox", func(c config.Config) any { return c.Runner.Codex.Sandbox },
		func(n *config.Config, s config.Config) { n.Runner.Codex.Sandbox = s.Runner.Codex.Sandbox }},
	{"runner.codex.add_dirs", func(c config.Config) any { return c.Runner.Codex.AddDirs },
		func(n *config.Config, s config.Config) { n.Runner.Codex.AddDirs = s.Runner.Codex.AddDirs }},
}

// runnerSections gives, per changed key liveconfig reports for the runner, its value after
// the fixed runner settings are kept.
var runnerSections = map[string]func(c config.Config) any{
	"runner.kind":        func(c config.Config) any { return c.Runner.Kind },
	"runner.roles":       func(c config.Config) any { return c.Runner.Roles },
	"runner.fake_script": func(c config.Config) any { return c.Runner.FakeScript },
	"runner.claude_bin":  func(c config.Config) any { return c.Runner.ClaudeBin },
	"runner.opencode":    func(c config.Config) any { return c.Runner.Opencode },
	"runner.codex":       func(c config.Config) any { return c.Runner.Codex },
}

// runCloseHook, when set (by tests only), is called right before a goal-limited run closes
// itself to goal requests (store.CloseGoalRun), with the run's ID.
var runCloseHook func(runID string)

// runScope is what a `mill run` holds while it runs, shared by its scheduler and its loop: the
// run lock and, for a run limited to a goal, the goals joined to it by
// `mill run <goal>` requests (joinrun.Request).
type runScope struct {
	env    Env
	s      *store.Store
	lock   *runlock.Lock
	goal   string   // the goal the run was started for; "" for every goal
	joined []string // goals taken into the run, in join order
	acting []string // the goals recorded as started: reported as killed when a signal ends the run
	// known are the goals approved before a limited run started: only a request takes them.
	known  map[string]bool
	closed bool // the run closed itself to requests
	// extra are the watched goals with ready tasks that the next scheduler run of a run of every
	// goal runs too: goals ScheduleCandidates does not list (adopt).
	extra []string
}

// lookGoals is the one decision that lists the goals the run looks for ready pending tasks in:
// the goals of its scope (goals, or for a run of every goal those ScheduleCandidates lists),
// then every goal it watches (watched: the goals its keep-watch records cover) not among them.
// A task a CI send-back put back to pending in a goal the run took up already verified is run
// by the run, as one of its own goals is.
func (sc *runScope) lookGoals(ctx context.Context, s *store.Store, watched []string) ([]string, error) {
	ids := sc.goals()
	if !sc.limited() {
		var err error
		if ids, err = scheduleGoals(ctx, s); err != nil {
			return nil, err
		}
	}
	for _, g := range watched {
		if !slices.Contains(ids, g) {
			ids = append(ids, g)
		}
	}
	return ids, nil
}

// scheduleGoals lists the goals the scheduler of every goal runs (store.ScheduleCandidates).
func scheduleGoals(ctx context.Context, s *store.Store) ([]string, error) {
	sch, err := s.ScheduleCandidates(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, g := range sch.Goals {
		ids = append(ids, g.ID)
	}
	return ids, nil
}

// adopt makes the scheduler run of the run accept the goals of ready (goals with ready tasks
// lookGoals found) it does not cover: a run limited to goals takes each into its scope as a
// join does; a run of every goal runs those ScheduleCandidates does not list along with the
// others (extra).
func (sc *runScope) adopt(ctx context.Context, s *store.Store, ready []string) error {
	if sc == nil {
		return nil
	}
	if !sc.limited() {
		ids, err := scheduleGoals(ctx, s)
		if err != nil {
			return err
		}
		sc.extra = nil
		for _, g := range ready {
			if !slices.Contains(ids, g) {
				sc.extra = append(sc.extra, g)
			}
		}
		return nil
	}
	for _, g := range ready {
		if slices.Contains(sc.goals(), g) {
			continue
		}
		if err := sc.lock.Join(g); err != nil {
			return fmt.Errorf("take watched goal %s into the run: %w; run `mill run %s` once this run has ended", g, err, g)
		}
		sc.joined = append(sc.joined, g)
		recordRunOps(ctx, sc.env, sc.s, "run", store.OpRunStart, []string{g})
		if !slices.Contains(sc.acting, g) {
			sc.acting = append(sc.acting, g)
		}
	}
	return nil
}

// start notes the goals already approved as a limited run starts: one approved later joins it.
func (sc *runScope) start(ctx context.Context) error {
	goals, err := sc.s.ListGoals(ctx)
	if err != nil {
		return fmt.Errorf("list the goals approved before the run: %w; check that the mill database is readable and retry", err)
	}
	sc.known = map[string]bool{}
	for _, g := range goals {
		sc.known[g.ID] = g.Status != store.GoalDraft
	}
	return nil
}

// newlyApproved lists the goals approved since a limited run started that can run and are not
// in the run yet.
func (sc *runScope) newlyApproved(ctx context.Context) ([]string, error) {
	if !sc.limited() {
		return nil, nil
	}
	goals, err := sc.s.ListGoals(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the goals approved during the run: %w; check that the mill database is readable and retry", err)
	}
	var out []string
	for _, g := range goals {
		if g.Status != store.GoalDraft && !sc.known[g.ID] && !slices.Contains(sc.goals(), g.ID) && scheduler.CheckGoal(ctx, sc.s, g.ID) == nil {
			out = append(out, g.ID)
		}
	}
	return out, nil
}

// limited reports whether the run is limited to goals: only such a run takes goal requests.
func (sc *runScope) limited() bool {
	return sc != nil && sc.goal != "" && sc.lock != nil
}

// goals lists the goals of a limited run (its goal, then the joined ones); nil for a run of
// every goal.
func (sc *runScope) goals() []string {
	if !sc.limited() {
		return nil
	}
	return append([]string{sc.goal}, sc.joined...)
}

// take consumes the goal requests made for this run and takes their goals into it: each is
// recorded in the lock (Lock.Join), added to the scope and recorded as a run start. Requests
// made for an earlier run are logged and not taken. It returns the goals taken.
func (sc *runScope) take(ctx context.Context) ([]string, error) {
	if !sc.limited() {
		return nil, nil
	}
	taken, stale, err := sc.s.TakeGoalRunRequests(ctx, sc.lock.RunID())
	if err != nil {
		return nil, err
	}
	for _, r := range stale {
		fmt.Fprintf(sc.env.Stdout, "goal %s: request made for an earlier run, not taken; run mill run %s\n", r.GoalID, r.GoalID)
	}
	// A goal approved since the run started joins it without a request.
	goals, err := sc.newlyApproved(ctx)
	if err != nil {
		return nil, err
	}
	for _, g := range goals {
		fmt.Fprintf(sc.env.Stdout, "goal %s: approved while this run is alive; it joins the run\n", g)
	}
	for _, r := range taken {
		goals = append(goals, r.GoalID)
	}
	var out []string
	for _, g := range goals {
		if slices.Contains(out, g) {
			continue
		}
		if err := sc.lock.Join(g); err != nil {
			return out, fmt.Errorf("take goal %s into the run: %w; run `mill run %s` once this run has ended", g, err, g)
		}
		if g != sc.goal && !slices.Contains(sc.joined, g) {
			sc.joined = append(sc.joined, g)
		}
		recordRunOps(ctx, sc.env, sc.s, "run", store.OpRunStart, []string{g})
		if !slices.Contains(sc.acting, g) {
			sc.acting = append(sc.acting, g)
		}
		out = append(out, g)
	}
	return out, nil
}

// close closes a limited run to goal requests (store.CloseGoalRun) right before it would
// end. When requests are still open it closes nothing and takes them instead: it returns the
// goals taken, which the run runs before it tries to end again.
func (sc *runScope) close(ctx context.Context) ([]string, error) {
	if !sc.limited() {
		return nil, nil
	}
	for {
		if runCloseHook != nil {
			runCloseHook(sc.lock.RunID())
		}
		approved, err := sc.newlyApproved(ctx)
		if err != nil {
			return nil, err
		}
		if len(approved) == 0 {
			pending, err := sc.s.CloseGoalRun(ctx, sc.lock.RunID())
			if err != nil || len(pending) == 0 {
				sc.closed = err == nil
				return nil, err
			}
		}
		taken, err := sc.take(ctx)
		if err != nil || len(taken) > 0 {
			return taken, err
		}
	}
}

// abandon closes a limited run that ends without close (it failed, was interrupted or its
// login expired), so no request is left open for it: a request that arrived too late to run
// is consumed and printed with the command that runs its goal. A request made before the run was
// stopped is told apart from one that arrived after it.
func (sc *runScope) abandon(ctx context.Context) {
	if !sc.limited() || sc.closed {
		return
	}
	bg := context.WithoutCancel(ctx)
	open, err := sc.s.GoalRunRequests(bg, sc.lock.RunID())
	if err != nil {
		fmt.Fprintf(sc.env.Stderr, "mill run: %v\n", err)
		return
	}
	inTime := map[int64]bool{}
	for _, r := range open {
		inTime[r.ID] = true
	}
	if runCloseHook != nil {
		runCloseHook(sc.lock.RunID())
	}
	for {
		pending, err := sc.s.CloseGoalRun(bg, sc.lock.RunID())
		if err != nil {
			fmt.Fprintf(sc.env.Stderr, "mill run: %v\n", err)
			return
		}
		if len(pending) == 0 {
			return
		}
		taken, stale, err := sc.s.TakeGoalRunRequests(bg, sc.lock.RunID())
		if err != nil {
			fmt.Fprintf(sc.env.Stderr, "mill run: %v\n", err)
			return
		}
		for _, r := range append(taken, stale...) {
			if inTime[r.ID] {
				fmt.Fprintf(sc.env.Stdout, "goal %s: requested, but this run was stopped before it could start the goal; run mill run %s\n", r.GoalID, r.GoalID)
				continue
			}
			fmt.Fprintf(sc.env.Stdout, "goal %s: requested, but this run ended before taking it; run mill run %s\n", r.GoalID, r.GoalID)
		}
	}
}

// activeGoals lists the goals of the limited run that can run (scheduler.CheckGoal), its
// goal first when it can. When none can it returns every goal of the run, so the scheduler
// reports why the run's goal cannot run.
func (sc *runScope) activeGoals(ctx context.Context) []string {
	all := sc.goals()
	var out []string
	for _, g := range all {
		if scheduler.CheckGoal(ctx, sc.s, g) == nil {
			out = append(out, g)
		}
	}
	if len(out) == 0 {
		return all
	}
	return out
}

// mergeRunResults adds the results of a later scheduler run to those of an earlier one: a
// goal both ran is reported as the later run left it.
func mergeRunResults(a, b scheduler.RunResult) scheduler.RunResult {
	for _, g := range b.Goals {
		if i := slices.IndexFunc(a.Goals, func(r scheduler.Result) bool { return r.GoalID == g.GoalID }); i >= 0 {
			a.Goals[i] = g
		} else {
			a.Goals = append(a.Goals, g)
		}
	}
	a.Tasks = append(a.Tasks, b.Tasks...)
	return a
}

// runRecord is the keeper watch record `mill run` writes from its start (the record of its goal,
// or of every goal without one). It stays live for the whole run: the run's loop records each
// watched goal, the run's goal too, on a per-goal record of its own.
type runRecord struct {
	*keepWatch
	watched bool // the run's loop keeps goals
}

// end ends the record when the run ends: a run that never watched leaves none behind (it kept no
// goal), one that did stops it.
func (r *runRecord) end(ctx context.Context) {
	switch {
	case !r.watched:
		if err := r.s.DeleteKeeperWatch(context.WithoutCancel(ctx), r.id); err != nil {
			fmt.Fprintf(r.env.Stderr, "%s: remove the record of the finished run: %v\n", r.name, err)
		}
	default:
		reason := watchRunEnded
		if ctx.Err() != nil {
			reason = watchInterrupted
		}
		r.stop(ctx, reason) // a failed write is printed by stop
	}
}

// watchRunEnded is the stop reason of the record of a `mill run` that ended.
const watchRunEnded = "run ended"

// run runs goal, "" for every approved goal and queued task, as the repository's scheduler.
// A run limited to goals (r.scope) runs every goal of its scope that can run, and takes the
// goals requested meanwhile into it. With r.closing it then closes the run to goal requests,
// running those that arrived after the scheduler's last poll before it returns.
func (r runScheduler) run(ctx context.Context, goal string) (res scheduler.RunResult, err error) {
	defer func() { r.ran.add(res) }()
	if r.keep != nil {
		r.keep.setScheduling(true)
		defer r.keep.setScheduling(false)
	}
	if !r.scope.limited() {
		res, err = r.runOnce(ctx, goal, nil)
		if r.scope == nil || len(r.scope.extra) == 0 || goal != "" || err != nil || ctx.Err() != nil {
			return res, err
		}
		// Watched goals with ready tasks the scheduler of every goal does not list (adopt).
		extra := r.scope.extra
		r.scope.extra = nil
		one, err := r.runOnce(ctx, extra[0], extra[1:])
		return mergeRunResults(res, one), err
	}
	for {
		if _, err := r.scope.take(context.WithoutCancel(ctx)); err != nil {
			return res, err
		}
		goals := r.scope.activeGoals(context.WithoutCancel(ctx))
		one, err := r.runOnce(ctx, goals[0], goals[1:])
		res = mergeRunResults(res, one)
		if err != nil || ctx.Err() != nil || !r.closing {
			return res, err
		}
		taken, err := r.scope.close(context.WithoutCancel(ctx))
		if err != nil || len(taken) == 0 {
			return res, err
		}
		for _, g := range taken {
			fmt.Fprintf(r.env.Stdout, "Goal %s requested; running it.\n", g)
		}
		// The retry this run was started with has been applied.
		r.retry = false
	}
}

// runOnce runs the scheduler once: goal and goals, or every approved goal and queued task when
// goal is "".
func (r runScheduler) runOnce(ctx context.Context, goal string, goals []string) (scheduler.RunResult, error) {
	env, paths, cfg, s, out := r.env, r.paths, r.cfg, r.s, r.env.Stdout
	if r.live != nil {
		cfg = r.live()
	}
	p, err := newPipeline(env, "run", paths, cfg, r.host, s, out)
	if err != nil {
		return scheduler.RunResult{}, err
	}
	// Agents run up to max_parallel at once; their gates take turns in max_parallel_gates slots
	// and hold no agent slot. At most max_in_flight tasks are started and unfinished. Each task
	// takes max_parallel_gates, with the rest of its config, from the config of its start
	// (Pipeline.Config).
	p.Config = r.live
	if r.env.battery != nil {
		// On battery the gates of the run take turns in fewer slots, and below
		// battery_min_level no gate starts (batteryGuard).
		p.GatePower = r.env.battery.gates
	}
	// The gates of the run's publisher and syncer (move before publish, restack) read
	// gate_max_load and gate_load_wait from the run's current config on each poll of their
	// load wait (publish.Options.Config).
	ctx = publish.WithConfig(ctx, r.live)
	// The scheduler holds each task's claim while RunTask runs; the auto-publish works under
	// the same claimer, so it takes the claim the pipeline has just finished with instead of
	// racing the scheduler for it.
	claimer := store.NewClaimer("run")
	runTask := p.Run
	so := syncer.Options{Store: s, Cfg: cfg, Paths: paths, Host: p.Host, Out: out, Stderr: env.Stderr, Claimer: claimer}
	landParent := syncer.LandParent(so)
	var ap *runPublisher
	if cfg.AutoPublish() {
		ap = &runPublisher{run: p.Run, env: env, p: p, worker: claimwork.Worker{Store: s, Claimer: claimer, Out: out, Cfg: cfg, Paths: paths,
			Host: p.Host, MaxParallelGates: cfg.MaxParallelGates, Who: "run", Verb: "rebased",
			LandParent: landParent, DetectLanding: syncer.DetectLanding(so)}}
		runTask = ap.runTask
	}
	// A task retried after its gate failed on its starting point is first brought up to date
	// with the base branch and its gate re-run there: it starts only once the base is green.
	// One retried after a flaky gate is only brought up to date.
	bc := retryBaseCheck{env: env, s: s, cfg: cfg, paths: paths, p: p, claimer: claimer, out: out, landParent: landParent}
	sch := &scheduler.Scheduler{Store: s, Claimer: claimer, MaxParallel: cfg.MaxParallel, MaxInFlight: cfg.MaxInFlight, RunTask: runTask, Out: out,
		NextRunner: p.NextRunner,
		// A verified task whose dependency got a new head follows it without an implementer turn.
		FollowTask: runFollowTask(p, s, cfg, paths, r.live, "run"),
		// A gate waiting for the machine load, and the battery below battery_min_level, hold the
		// start of every agent: no new task, no next agent phase.
		LoadHold: agentLoadHold(env, s)}
	if bat := r.env.battery; bat != nil {
		// Each change of the battery limits is printed in the scheduler's log.
		bat.setLog(sch.Logf)
		// A task held back by max_in_flight says so when the battery set that bound.
		sch.BatteryAgents = bat.agents
	}
	var takeGoals func(context.Context) ([]string, error)
	if r.scope.limited() {
		takeGoals = r.scope.take
	}
	if r.live != nil {
		// A changed max_parallel or max_in_flight applies to the next start.
		sch.Limits = func() (int, int, int) {
			c := r.live()
			return c.MaxParallel, c.MaxInFlight, c.MaxParallelGates
		}
	}
	if r.keep != nil {
		// The keeper step shares the agent slots and the desk, not the pipeline: the scheduler
		// starts its agents too, which count against max_parallel together with its own.
		sch.Slots, sch.Desk = r.keep.slots, r.keep.desk
	}
	if r.afterTask != nil {
		sch.RunTask = func(ctx context.Context, id string) (pipeline.Outcome, error) {
			defer r.afterTask(ctx)
			return runTask(ctx, id)
		}
	}
	// The keeper work the keeper passes queued (CI fixers, gates) runs next to the tasks, under
	// the run's own keeper work claimer (keeperWorkClaimer), pipeline, live config and agent
	// slots.
	kwClaimer := keeperWorkClaimer("run")
	kw := &runCommand{env: env, who: "run", s: s, claimer: kwClaimer, now: env.now, opts: func() keeper.Options {
		c := cfg
		if r.live != nil {
			c = r.live()
		}
		return keeper.Options{Store: s, Cfg: c, Config: r.live, Paths: paths, Host: p.Host, Pipeline: p, Out: out,
			Stderr: env.Stderr, MaxParallelGates: c.MaxParallelGates, Claimer: kwClaimer, Sleep: env.FetchSleep}
	}}
	if r.keep != nil {
		kw.gateEnded = r.keep.gateEnded
	}
	// Only the run runs gate commands (it holds the run lock): `mill keep --watch` never claims
	// them. The gate host is selected at the first one.
	var gateHost struct {
		once sync.Once
		h    host.Host
		err  error
	}
	kw.gates = func() (gatecmd.Deps, error) {
		gateHost.once.Do(func() { gateHost.h, gateHost.err = selectGateHost(env, paths, cfg) })
		if gateHost.err != nil {
			return gatecmd.Deps{}, fmt.Errorf("select the host of the gate: %w; check host.kind in the config", gateHost.err)
		}
		live := func() config.Config {
			if r.live != nil {
				return r.live()
			}
			return cfg
		}
		return gatecmd.Deps{Store: s, Config: live, Paths: paths, Host: gateHost.h, Now: env.now, Log: out}, nil
	}
	ro := scheduler.RunOptions{
		Options: scheduler.Options{RetryBlocked: r.retry, WaitOnLimit: r.waitLimit,
			// The run's sleep assertion, held while an agent, a gate or a keeper item runs.
			Awake: r.awake,
			// A retried task whose dependencies moved is first moved onto them, as
			// `mill task rebase` does, resolving a conflict.
			// One blocked by a failed publish is moved and published.
			Reprepare: func(ctx context.Context, t store.Task) error {
				rv := &taskmove.Resolver{Pipeline: p, Out: out, Who: "run"}
				// One its verifier rejected is implemented and verified again: it stays
				// pending, only moved onto its current base.
				rejected, err := verifierRejected(ctx, s, t.ID)
				if err != nil {
					return err
				}
				if rejected {
					if t.Status != store.TaskPending {
						if err := s.RetryTask(ctx, t.ID); err != nil {
							return err
						}
					}
					fmt.Fprintf(out, "%s: its verifier rejected its last head: back to pending, to be implemented and verified again. Next: %s\n", t.ID, retryNext(t.ID))
					if t, err = s.GetTask(ctx, t.ID); err != nil {
						return err
					}
					t.RestackBlockedFrom = ""
					return reprepareTask(ctx, env, s, cfg, paths, rv, t)
				}
				if publishBlocked(t) {
					return republishBlocked(ctx, env, s, cfg, paths, claimer, rv, t)
				}
				return reprepareTask(ctx, env, s, cfg, paths, rv, t)
			},
			BaseCheck:     bc.check,
			BringUpToDate: bc.bringUpToDate,
			Reach:         runReach(env, paths, cfg),
			OnReachable:   ap.drainOnReachable(goal, goals),
			// A task that failed on the host goes back to pending at once while the host
			// works, and holds the run while it does not.
			HostCheck: func(ctx context.Context) error { return host.Check(ctx, p.Host) },
			RepoDir:   paths.Root, BaseBranch: cfg.BaseBranch, Remote: cfg.Remote},
		Goal:         goal,
		Goals:        goals,
		TakeGoals:    takeGoals,
		PollInterval: env.SchedulerPoll,
		Commands:     kw,
	}
	if r.keep != nil {
		// A merge timer's keeper pass that fails on the host holds the run as a task would.
		ro.KeeperHost = &r.keep.hostFails
	}
	res, err := sch.Run(ctx, ro)
	if err != nil || ctx.Err() != nil {
		return res, err
	}
	// The scheduler ends a goal once none of its tasks runs, also while a retry-held item of
	// it still moves or publishes a held task. A goal that ended blocked while such an item
	// gave its task its status back is run once more, without the retry, so it ends with the
	// status its tasks have now.
	var again []string
	for _, g := range res.Goals {
		if g.Status == store.GoalBlocked && kw.retried(g.GoalID) {
			again = append(again, g.GoalID)
		}
	}
	if len(again) == 0 {
		return res, nil
	}
	ro.RetryBlocked, ro.Goal, ro.Goals, ro.TakeGoals = false, again[0], again[1:], nil
	one, err := sch.Run(ctx, ro)
	return mergeRunResults(res, one), err
}

// runCommand is the keeper work queue a run's scheduler (scheduler.Commands) or the run's
// own worker (drainCommand) takes items from: it claims them with claimer and
// runs each with keeper.RunWork and the options opts returns at its start; retry-held items
// it runs itself (retryHeld).
type runCommand struct {
	env     Env
	who     string // the command that moves a retried task (taskmove.Resolver.Who)
	s       *store.Store
	claimer store.Claimer
	now     func() time.Time
	opts    func() keeper.Options
	// gates, when set, makes the queue run gate commands (gatecmd.RunQueued) with the deps it
	// returns; nil leaves them queued, as `mill keep --watch` does.
	gates func() (gatecmd.Deps, error)
	// gateEnded, when set, is called once a gate command on a task ended: the keeper queues its
	// re-gates as gate commands and acts on their end (re-publish, fixer) in its next pass.
	gateEnded func(ctx context.Context)

	mu    sync.Mutex
	freed map[string]bool // goals a retry-held item gave a held task's status back in
}

// retried reports whether a retry-held item gave a held task of goal its status back.
func (w *runCommand) retried(goal string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.freed[goal]
}

// filter is the claim filter for kinds: without the gate kind unless w runs gate commands.
func (w *runCommand) filter(kinds []string) store.ClaimFilter {
	f := store.ClaimFilter{}
	for _, k := range kinds {
		if k != store.CommandGate || w.gates != nil {
			f.Kinds = append(f.Kinds, k)
		}
	}
	return f
}

// Claim takes the next queued item the claimer can take (store.ClaimCommand), never a gate
// command: the scheduler claims those by kind (ClaimKinds), with a gate slot held.
func (w *runCommand) Claim(ctx context.Context) (store.Command, bool, error) {
	return w.s.ClaimCommand(ctx, w.claimer, w.now(), w.filter(slices.DeleteFunc(store.ClaimAll().Kinds, isGateKind)))
}

func isGateKind(k string) bool { return k == store.CommandGate }

// ClaimKinds takes the next queued item of f's kinds (scheduler.KindClaimer); pending leaves
// it unstarted.
func (w *runCommand) ClaimKinds(ctx context.Context, f store.ClaimFilter, pending bool) (store.Command, bool, error) {
	f = w.filter(f.Kinds)
	if pending {
		return w.s.ClaimCommandPending(ctx, w.claimer, w.now(), f)
	}
	return w.s.ClaimCommand(ctx, w.claimer, w.now(), f)
}

// ClaimPending takes the next queued item the claimer can take without starting it
// (store.ClaimCommandPending), for the scheduler to start once it has room
// (scheduler.CommandTracker).
func (w *runCommand) ClaimPending(ctx context.Context) (store.Command, bool, error) {
	return w.s.ClaimCommandPending(ctx, w.claimer, w.now(), w.filter(slices.DeleteFunc(store.ClaimAll().Kinds, isGateKind)))
}

// Waiting records note as what the claimed, unstarted item waits on.
func (w *runCommand) Waiting(ctx context.Context, item store.Command, note string) error {
	return w.s.SetCommandWaiting(ctx, item.ID, w.claimer.Owner, note)
}

// Start records that the claimed item starts its work now, by the run's clock.
func (w *runCommand) Start(ctx context.Context, item store.Command) error {
	return w.s.StartCommand(ctx, item.ID, w.claimer.Owner, w.now())
}

// stepCommand is the keeper work queue of the watch whose keeper step is step: claimed with
// a claimer of its own (keeperWorkClaimer) and run with the step's pipeline and the live
// config, writing to out.
func stepCommand(env Env, s *store.Store, paths project.Paths, step *runKeeperStep, out io.Writer) *runCommand {
	claimer := keeperWorkClaimer(step.name())
	return &runCommand{env: env, who: step.name(), s: s, claimer: claimer, now: env.now, opts: func() keeper.Options {
		c := env.liveConfig()
		return keeper.Options{Store: s, Cfg: c, Config: env.liveConfig, Paths: paths, Host: step.p.Host, Pipeline: step.p,
			Out: out, Stderr: env.Stderr, MaxParallelGates: c.MaxParallelGates, Claimer: claimer, Sleep: env.FetchSleep}
	}, gateEnded: step.gateEnded}
}

// drainGates runs the queued gate commands of kw (drainGate) on a goroutine of its own beside
// the worker of drainCommand, until ctx ends or stop is called, while may (when set) allows
// it. That worker runs one item at a time, and a CI fixer it runs can be held for as long as
// its agent works: a gate command a keeper pass waits for (a combined check's probe, a
// re-gate) is run here meanwhile, so the pass ends and the next one lands merges and moves
// their dependents. Gate slots (store.TryGateSlot) bound how many gate commands run at once
// over both workers. With nothing to claim it polls again every env.SchedulerPoll
// (scheduler.DefaultPollInterval when unset). A failure to read or write the queue is printed
// and retried. kw.gates must be set. stop waits for the goroutine to end; end is closed when
// it returns, the gate end (pipeline.WithGateEnd) of the pipelines the run's workers start.
func drainGates(ctx context.Context, env Env, s *store.Store, kw *runCommand, may func() bool) (stop func(), end <-chan struct{}) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	poll := env.SchedulerPoll
	if poll <= 0 {
		poll = scheduler.DefaultPollInterval
	}
	go func() {
		defer close(done)
		t := time.NewTimer(0)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			ran := false
			if may == nil || may() {
				var err error
				ran, err = drainGate(ctx, env, s, kw)
				if err != nil && ctx.Err() == nil {
					fmt.Fprintf(env.Stderr, "mill %s: %v; the gate command worker tries again\n", kw.who, err)
				}
			}
			if ran {
				t.Reset(0)
			} else {
				t.Reset(poll)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}, done
}

// keeperWorkClaimer is the claimer the queued keeper work of command (run, keep) is claimed
// and run with. It is the work's own, shared with no pass, sync or scheduler: ClaimCommand
// takes an item whose task its claimer already holds, and the holder releasing that claim
// when it is done would take it from the running item too, leaving the task free for another
// claimer and the item to find it busy and drop the work.
func keeperWorkClaimer(command string) store.Claimer {
	return store.NewClaimer(command + "-keeper-work")
}

// RunsRetryHeld makes the scheduler queue a retry of a held task as a retry-held item
// (scheduler.RetryHeldRunner) instead of re-preparing it inline.
func (w *runCommand) RunsRetryHeld() bool { return true }

// RunsGates reports whether the queue runs gate commands (it has gate deps), so the scheduler
// starts no gate executor of its own (scheduler.GateRunner).
func (w *runCommand) RunsGates() bool { return w.gates != nil }

// Run runs the claimed item. What it did, or why it did nothing, is in the run's output.
func (w *runCommand) Run(ctx context.Context, item store.Command) error {
	_, err := w.RunOutcome(ctx, item)
	return err
}

// RunResult runs the claimed item (scheduler.ResultRunner). A gate command runs through
// gatecmd.RunQueued, which ends it itself (done, failed or skipped) and writes its result
// file; the error returned wraps scheduler.ErrCommandSkipped so the scheduler records the
// end the command already has instead of ending it again.
func (w *runCommand) RunResult(ctx context.Context, item store.Command) (string, string, error) {
	if item.Kind != store.CommandGate {
		out, err := w.RunOutcome(ctx, item)
		return out, "", err
	}
	if w.gates == nil {
		return "", "", fmt.Errorf("gate command %d: this command does not run gate commands; run `mill run`", item.ID)
	}
	d, err := w.gates()
	if err != nil {
		return "", "", fmt.Errorf("gate command %d: %w", item.ID, err)
	}
	o, err := gatecmd.RunQueued(ctx, d, item)
	defer w.endedGate(ctx, item)
	if err != nil {
		return "", "", err
	}
	return "", "", fmt.Errorf("gate %s: %s: %w", o.Status, o.Reason, scheduler.ErrCommandSkipped)
}

// endedGate tells w.gateEnded that gate command item ended, unless it has no task, it is the
// gate of a task's attempt (the attempt's pipeline acts on its result, and a pass it started
// would take up work, such as a dependent's restack, that waits for the next merge check) or
// ctx ended (an interrupted command stays running).
func (w *runCommand) endedGate(ctx context.Context, item store.Command) {
	if w.gateEnded != nil && item.TaskID != "" && !gatecmd.AwaitedByAttempt(item) && ctx.Err() == nil {
		w.gateEnded(ctx)
	}
}

// RunOutcome runs the claimed item (scheduler.OutcomeRunner). A retry-held item's outcome is
// its task's new status, or `nothing to do`; other items have none.
func (w *runCommand) RunOutcome(ctx context.Context, item store.Command) (string, error) {
	if item.Kind == store.CommandRetryHeld {
		return w.retryHeld(ctx, item)
	}
	_, err := keeper.RunWork(ctx, w.opts(), item)
	return "", err
}

// retryHeld runs the retry-held item under the claim ClaimCommand took on its task. A task
// that still keeps its approval (publish-blocked, or held for a flaky gate) is re-published
// (republishBlocked) or moved (reprepareTask), as a retry does inline; the outcome is the
// task's new status. One that no longer does has nothing to do.
func (w *runCommand) retryHeld(ctx context.Context, item store.Command) (string, error) {
	const nothing = "nothing to do"
	o := w.opts()
	t, err := w.s.GetTask(ctx, item.TaskID)
	if err != nil {
		return "", fmt.Errorf("retry %s: read the task: %w; run `mill task retry %s`", item.TaskID, err, item.TaskID)
	}
	held := publishBlocked(t)
	if !held && claimwork.RestackBlocked(t) {
		br, err := w.s.GetBranch(ctx, t.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", fmt.Errorf("retry %s: read its branch: %w", t.ID, err)
		}
		held = err == nil && claimwork.FlakyHeld(t, br)
	}
	if !held {
		fmt.Fprintf(w.env.Stdout, "%s: retry: %s\n", t.ID, nothing)
		return nothing, nil
	}
	rejected, err := verifierRejected(ctx, w.s, t.ID)
	if err != nil {
		return "", fmt.Errorf("retry %s: %w", t.ID, err)
	}
	if rejected {
		if err := w.s.RetryTask(ctx, t.ID); err != nil {
			return "", fmt.Errorf("retry %s: %w; run `mill task retry %s`", t.ID, err, t.ID)
		}
		fmt.Fprintf(w.env.Stdout, "%s: its verifier rejected its last head: back to pending, to be implemented and verified again. Next: %s\n", t.ID, retryNext(t.ID))
		w.mu.Lock()
		if w.freed == nil {
			w.freed = map[string]bool{}
		}
		w.freed[t.GoalID] = true
		w.mu.Unlock()
		return store.TaskPending, nil
	}
	rv := &taskmove.Resolver{Pipeline: o.Pipeline, Out: o.Out, Who: w.who}
	if publishBlocked(t) {
		err = republishBlocked(ctx, w.env, w.s, o.Cfg, o.Paths, w.claimer, rv, t)
	} else {
		err = reprepareTask(ctx, w.env, w.s, o.Cfg, o.Paths, rv, t)
	}
	now, gerr := w.s.GetTask(context.WithoutCancel(ctx), t.ID)
	if err != nil {
		return "", errors.Join(err, gerr)
	}
	if gerr != nil {
		return "", gerr
	}
	// The same lines the scheduler logs after re-preparing a held task inline.
	switch {
	case now.Status == store.TaskBlocked:
		fmt.Fprintf(w.env.Stdout, "%s: %s: %s\n", t.ID, store.TaskBlocked, now.Reason)
	case publishBlocked(t):
		fmt.Fprintf(w.env.Stdout, "%s: %s; retried without a new attempt\n", t.ID, now.Status)
	default:
		fmt.Fprintf(w.env.Stdout, "%s: %s again: its gate passed\n", t.ID, now.Status)
	}
	if now.Status != store.TaskBlocked {
		w.mu.Lock()
		if w.freed == nil {
			w.freed = map[string]bool{}
		}
		w.freed[now.GoalID] = true
		w.mu.Unlock()
	}
	return now.Status, nil
}

// watchPublishedGoal reports whether goal is done, published or queued to publish, and not
// landed yet: the state in which `mill run <goal>` has nothing to run and only keeps it. An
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

// runLoop is the loop of `mill run`. Each round runs the work that is due, first the run's own
// (own; nil when its goal is published already), and makes sure that a keeper pass ran in the
// last interval: the merge timer's (rs.keep), which goes on whether or not tasks run. The loop
// ends when no goal of the repository is unlanded with a published or queued task
// (runWatchedGoals) and no goal the run covers waits for the operator (operatorBlockedGoals),
// or when ctx is cancelled. While a covered goal is blocked the run says so once and stays up
// idle, taking retry and goal requests as they arrive.
// The goals are listed again each round, so goals published meanwhile are kept too. A goal
// whose pass fails is reported and the run goes on. Ready pending tasks are run with rs:
// those of the goals in the run's scope (rs.scope: goal and the goals joined to it) when goal
// is set (the run's goal argument), otherwise those of every approved goal. A goal requested
// for the run (`mill run <goal>` while it holds the lock), or approved since a run limited to
// goals started, is run as it arrives, and a run
// limited to goals closes itself to requests before it stops: one that arrived meanwhile is
// run first. The caller keeps holding the run lock. It returns ExitNotVerified when a goal blocked
// while its tasks ran or the login expired, ExitError when the run failed and ExitOK
// otherwise.
func runLoop(ctx context.Context, rs runScheduler, goal string, interval time.Duration, own func(runScheduler) (int, bool)) int {
	if rs.ran == nil {
		rs.ran = &ranGoals{}
	}
	env, s, step := rs.env, rs.s, rs.keep
	listGoals, who := runWatchedGoals, "run"
	var shownMu sync.Mutex
	var shown []string // the goals the last Watching line listed
	// show prints the goals the run keeps until they land when they changed: as the run starts
	// and from a goal's first publish on, whether or not tasks run.
	show := func(ctx context.Context) {
		shownMu.Lock()
		defer shownMu.Unlock()
		goals, err := listGoals(ctx, s)
		if err != nil {
			return // the loop lists them too, and reports the failure
		}
		var ids []string
		for _, g := range goals {
			ids = append(ids, g.ID)
		}
		if len(ids) > 0 && !slices.Equal(ids, shown) {
			fmt.Fprintf(env.Stdout, "Watching %s until %s (every %s); Ctrl-C to stop.\n",
				strings.Join(ids, ", "), pick(len(ids), "it lands", "they land"), interval)
		}
		shown = ids
	}
	rs.afterTask = show
	show(ctx)
	again := "mill run"
	if goal != "" {
		again += " " + goal
	}
	code := ExitOK
	if own != nil {
		c, goOn := own(rs)
		if code = c; !goOn || (ctx.Err() != nil && len(shown) == 0) {
			return code
		}
	}
	seen := step.passes.Load() // the passes done when the last work ended or the last wait began
	// The run's own record (rs.record) stays live until the run ends, whatever its goal does:
	// each watched goal, the run's goal too, has a per-goal record of its own, started when it
	// enters the watch and ended when it leaves it.
	records := map[string]*keepWatch{} // the record of each watched goal's watch
	// watched are the goals the run's keep-watch records cover, kept after a record ends: a CI
	// send-back puts a task of such a goal back to pending, which can take the goal out of the
	// watch, and the run looks for ready tasks in it (runScope.lookGoals).
	var watched []string
	if rs.record != nil {
		rs.record.watched = true
	}
	// endRecord ends goal g's record for reason: after the pass last[g] when there is one. The
	// passes of the run's goal record their step on the run's own record again.
	endRecord := func(g string, last map[string]watchGoalPass, reason string) bool {
		w := records[g]
		delete(records, g)
		if rs.record != nil && g == goal {
			step.setWatch(g, rs.record.keepWatch)
		} else {
			step.setWatch(g, nil)
		}
		if p, ok := last[g]; ok {
			return w.finish(ctx, p.actions, p.err, reason, ExitOK) == ExitOK
		}
		return w.stop(ctx, reason)
	}
	// stopAll ends every record for reason and returns c, or ExitError when a record failed.
	stopAll := func(last map[string]watchGoalPass, reason string, c int) int {
		for _, g := range slices.Sorted(maps.Keys(records)) {
			if !endRecord(g, last, reason) {
				c = ExitError
			}
		}
		return c
	}
	interrupted := func(last map[string]watchGoalPass) int {
		// The merge timer lands goals between passes, so a goal still recorded may have landed
		// since the last refresh: it is reported as landed, not as still unlanded. The store is
		// read without ctx, which is cancelled here.
		for _, g := range slices.Sorted(maps.Keys(records)) {
			gl, err := s.GetGoal(context.WithoutCancel(ctx), g)
			if err != nil || gl.Status != store.GoalLanded {
				continue
			}
			fmt.Fprintf(env.Stdout, "Landed: %s\n", g)
			if !endRecord(g, last, watchLanded) {
				code = ExitError
			}
		}
		if ids := slices.Sorted(maps.Keys(records)); len(ids) > 0 {
			fmt.Fprintf(env.Stdout, "Stopped watching %s; %s not landed yet. Run `mill run` to watch %s again.\n",
				strings.Join(ids, ", "), pick(len(ids), "it has", "they have"), pick(len(ids), "it", "them"))
		}
		return stopAll(last, watchInterrupted, finalCode(ctx, rs, code))
	}
	// failed ends a watch that cannot go on because err (not yet printed) happened in step.
	failed := func(last map[string]watchGoalPass, step string, err error) int {
		if ctx.Err() != nil {
			return interrupted(last)
		}
		fmt.Fprintf(env.Stderr, "mill %s: watching: %s: %v; fix the cause, then run `mill run` to watch again\n", who, step, err)
		return stopAll(last, watchPassFailed, ExitError)
	}
	// refresh lists the watched goals and ends the records of the goals that left the watch
	// after the pass last, printing those that landed. A watched goal whose tasks have all
	// landed, but which is not marked landed yet (its last task landed after the pass's sync, by
	// the merge timer), stays watched: landing is true then, and the next pass marks it landed.
	// ok is false when a record failed.
	refresh := func(last map[string]watchGoalPass) (ids []string, landing, ok bool, err error) {
		goals, err := listGoals(ctx, s)
		if err != nil {
			return nil, false, true, err
		}
		for _, g := range goals {
			ids = append(ids, g.ID)
		}
		for _, g := range slices.Sorted(maps.Keys(records)) {
			if slices.Contains(ids, g) {
				continue
			}
			gl, err := s.GetGoal(ctx, g)
			if err != nil {
				return nil, false, true, fmt.Errorf("read goal %s: %w", g, err)
			}
			reason := watchNotWatched
			if gl.Status == store.GoalLanded {
				fmt.Fprintf(env.Stdout, "Landed: %s\n", g)
				reason = watchLanded
			} else if l, err := allLanded(ctx, s, g); err != nil {
				return nil, false, true, err
			} else if l {
				ids, landing = append(ids, g), true
				continue
			}
			if !endRecord(g, last, reason) {
				return nil, false, false, nil
			}
		}
		return ids, landing, true, nil
	}
	done := func() int {
		fmt.Fprintln(env.Stdout, "Nothing left to watch: no goal of this repository is published and unlanded.")
		return finalCode(ctx, rs, code)
	}
	// The keeper work the passes queue (CI fixers, gates) while no scheduler runs is run by
	// workers of the run's own; while the scheduler runs tasks, it claims that work itself.
	kw := stepCommand(env, s, rs.paths, step, env.Stdout)
	kw.gates = drainGateDeps(env, s, kw)
	stopGates, gateEnd := drainGates(ctx, env, s, kw, step.mayDrain)
	defer stopGates()
	// The CI fixers drainCommand runs wait on the gate worker above for their gates, and on the
	// run's agent worker (drainAgents) for their attempts.
	stop := drainCommand(agentcmd.WithDesk(pipeline.WithGateEnd(ctx, gateEnd), step.desk), env, s, kw, step.mayDrain)
	defer stop()
	// runAdded runs the tasks found while watching; stop is true when the watch ends with c.
	runAdded := func() (c int, stop bool) {
		c, goOn := runAddedTasks(ctx, rs, goal)
		if c != ExitOK {
			code = c
		}
		if !goOn {
			reason := watchPassFailed
			if ctx.Err() != nil {
				reason = watchInterrupted
			}
			return stopAll(nil, reason, code), true
		}
		if ctx.Err() != nil {
			return interrupted(nil), true
		}
		seen = step.passes.Load()
		return 0, false
	}
	// The ready tasks (with the status event each had then, see offerReady), and the goals with a
	// retry request, endRun ran since goals were last watched.
	offered, offeredRetry := map[string]int64{}, map[string]bool{}
	// waiting are the lines the run last printed about its blocked goals; idle is set by an
	// endRun that left the run waiting on them.
	var waiting []string
	idle := false
	// endRun ends the run once nothing is left to keep and the running keeper pass ended. The
	// tasks whose flaky fix landed last are retried first: no later merge check does. A goal
	// the run takes with ready tasks (released by such a retry, or approved while it ran) is run
	// first, but a task still ready after that with no newer status event is one the scheduler
	// cannot start: it does not keep the run alive. Retry requests are treated the same. A run limited to goals then closes itself to goal requests, and runs
	// those that arrived meanwhile instead of ending. stop is false when the run goes on.
	endRun := func() (c int, stop bool) {
		step.stop()
		defer step.resume()
		// No merge check runs while the holds are retried: one would hold the claim of a held
		// task (it has a published commit), which the retry then skips, and no later check
		// retries it.
		step.checks.Lock()
		err := step.retryHolds(ctx)
		step.checks.Unlock()
		if err != nil {
			return failed(nil, "retry the blocked tasks whose condition holds", err), true
		}
		if goals, err := listGoals(ctx, s); err != nil {
			return failed(nil, "list the watched goals", err), true
		} else if len(goals) > 0 {
			clear(offered)
			clear(offeredRetry)
			return 0, false // the pass or the retry that just ended published
		}
		// The blocked goals are read before the ready tasks: a task retried between the two
		// reads is then seen by one of them, so the run does not end on it.
		covered := rs.scope.goals()
		if !rs.scope.limited() {
			covered = rs.scope.acting
		}
		blocked, err := operatorBlockedGoals(ctx, s, covered)
		if err != nil {
			return failed(nil, "list the blocked goals", err), true
		}
		tasks, err := readyTasks(ctx, s, rs.scope, watched)
		if err != nil {
			return failed(nil, "list the ready tasks", err), true
		}
		ready, err := offerReady(ctx, s, tasks, offered)
		if err != nil {
			return failed(nil, "read the status events of the ready tasks", err), true
		}
		retries, err := requestedRetryGoals(ctx, s, rs.scope.goals())
		if err != nil {
			return failed(nil, "read the retry requests", err), true
		}
		// A request the scheduler consumed is no longer offered: a later one for its goal is run.
		maps.DeleteFunc(offeredRetry, func(g string, _ bool) bool { return !slices.Contains(retries, g) })
		retries = slices.DeleteFunc(retries, func(g string) bool { return offeredRetry[g] })
		for _, g := range retries {
			offeredRetry[g] = true
		}
		if len(ready) > 0 || len(retries) > 0 {
			if len(ready) > 0 {
				fmt.Fprintf(env.Stdout, "%s %s %s new tasks; running them.\n", pick(len(ready), "Goal", "Goals"),
					strings.Join(ready, ", "), pick(len(ready), "has", "have"))
			}
			if len(retries) > 0 {
				fmt.Fprintf(env.Stdout, "Retry requested for %s; putting the blocked and failed tasks back to pending and running them.\n", retryRequestTargets(retries))
			}
			if err := rs.scope.adopt(ctx, s, ready); err != nil {
				return failed(nil, "take the watched goals with ready tasks", err), true
			}
			step.resume()
			return runAdded()
		}
		// A goal the run covers that waits for the operator keeps the run up, idle, open to goal
		// and retry requests: it closes only once no such goal is left.
		if len(blocked) > 0 {
			if taken, err := rs.scope.take(ctx); err != nil {
				return failed(nil, "take the requested goals", err), true
			} else if len(taken) > 0 {
				for _, g := range taken {
					fmt.Fprintf(env.Stdout, "Goal %s requested; running it.\n", g)
				}
				step.resume()
				return runAdded()
			}
			lines, err := blockedGoalLines(ctx, s, blocked)
			if err != nil {
				return failed(nil, "read what clears the blocked goals", err), true
			}
			if !slices.Equal(lines, waiting) {
				for _, l := range lines {
					fmt.Fprintln(env.Stdout, l)
				}
			}
			waiting, idle = lines, true
			return 0, false
		}
		waiting = nil
		taken, err := rs.scope.close(ctx)
		if err != nil {
			return failed(nil, "close the run to goal requests", err), true
		}
		if len(taken) == 0 {
			return done(), true
		}
		for _, g := range taken {
			fmt.Fprintf(env.Stdout, "Goal %s requested; running it.\n", g)
		}
		step.resume()
		return runAdded()
	}
	// endOrWait is endRun, followed by an interval of waiting when the run waits for the
	// operator: no agent and no gate run until a request or a retry gives it work again.
	endOrWait := func() (c int, stop bool) {
		idle = false
		if c, stop := endRun(); stop {
			return c, true
		}
		if idle && (!env.keepWait(ctx, interval) || ctx.Err() != nil) {
			return interrupted(nil), true
		}
		return 0, false
	}
	rushed := false // the last pass ran at once for a goal not marked landed yet
	for {
		if ctx.Err() != nil {
			return interrupted(nil)
		}
		show(ctx)
		ids, _, ok, err := refresh(nil)
		if !ok {
			return ExitError
		}
		if err != nil {
			return failed(nil, "list the watched goals", err)
		}
		if len(ids) == 0 {
			if c, stop := endOrWait(); stop {
				return c
			}
			continue
		}
		for _, g := range ids {
			if records[g] == nil {
				w := startKeepWatch(ctx, env, s, who, rs.paths.Root, g, again)
				if w == nil {
					return stopAll(nil, watchPassFailed, ExitError)
				}
				records[g] = w
				step.setWatch(g, w) // the passes record g's step on it
				if !slices.Contains(watched, g) {
					watched = append(watched, g)
				}
			}
			if !records[g].passStarted(ctx) {
				return ExitError
			}
		}
		// A failed pass is printed by the step; the next one may succeed.
		last, _ := step.passSince(ctx, seen, ids)
		seen = step.passes.Load()
		if ctx.Err() != nil {
			return interrupted(last)
		}
		ready, err := readyGoals(ctx, s, rs.scope, watched)
		if err != nil {
			return failed(last, "list the ready tasks", err)
		}
		// A retry request (`mill run --retry-blocked` while this run holds the lock) is
		// applied by the run of ready tasks below: the scheduler consumes it as it starts.
		retries, err := requestedRetryGoals(ctx, s, rs.scope.goals())
		if err != nil {
			return failed(last, "read the retry requests", err)
		}
		// So is a goal requested for this run (`mill run <goal>`): the run takes it into its scope.
		var requested []string
		if rs.scope.limited() {
			reqs, err := s.GoalRunRequests(ctx, rs.scope.lock.RunID())
			if err != nil {
				return failed(last, "read the goal run requests", err)
			}
			for _, r := range reqs {
				if !slices.Contains(requested, r.GoalID) {
					requested = append(requested, r.GoalID)
				}
			}
		}
		// And a goal approved since the run started.
		approved, err := rs.scope.newlyApproved(ctx)
		if err != nil {
			return failed(last, "list the newly approved goals", err)
		}
		left, landing, ok, err := refresh(last)
		if !ok {
			return ExitError
		}
		if err != nil {
			return failed(last, "list the watched goals", err)
		}
		// The pass after a run of ready tasks follows it, at a time not known yet.
		end, next := env.now(), time.Time{}
		rush := landing && !rushed
		if len(ready) == 0 && len(retries) == 0 && len(requested) == 0 && len(approved) == 0 && !rush {
			next = end.Add(interval)
		}
		for _, g := range slices.Sorted(maps.Keys(records)) {
			if !records[g].passEnded(ctx, end, last[g].actions, last[g].err, next) {
				return ExitError
			}
		}
		deliverPass(ctx, env, s, rs.paths.Root, "mill run")
		if len(ready) > 0 || len(retries) > 0 || len(requested) > 0 || len(approved) > 0 {
			if len(ready) > 0 {
				fmt.Fprintf(env.Stdout, "%s %s %s new tasks; running them.\n", pick(len(ready), "Goal", "Goals"),
					strings.Join(ready, ", "), pick(len(ready), "has", "have"))
			}
			if len(retries) > 0 {
				fmt.Fprintf(env.Stdout, "Retry requested for %s; putting the blocked and failed tasks back to pending and running them.\n", retryRequestTargets(retries))
			}
			for _, g := range requested {
				fmt.Fprintf(env.Stdout, "Goal %s requested; running it.\n", g)
			}
			if err := rs.scope.adopt(ctx, s, ready); err != nil {
				return failed(last, "take the watched goals with ready tasks", err)
			}
			if c, stop := runAdded(); stop {
				return c
			}
			continue
		}
		if len(left) == 0 {
			if c, stop := endOrWait(); stop {
				return c
			}
			continue
		}
		show(ctx)
		if rushed = rush; rush {
			continue
		}
		if !env.keepWait(ctx, interval) || ctx.Err() != nil {
			return interrupted(nil)
		}
	}
}

// offerReady lists the goals of the tasks of ready (readyTasks) the run has not run yet: those
// not in offered, and those with a newer status event than the one offered remembers for them
// (a retry, a grant or a send-back records one, also when the task blocked and was put back
// between two looks). It notes in offered the latest status event of each task it takes.
func offerReady(ctx context.Context, s *store.Store, ready []store.Task, offered map[string]int64) ([]string, error) {
	var goals []string
	for _, t := range ready {
		events, err := s.TaskEvents(ctx, t.ID)
		if err != nil {
			return nil, fmt.Errorf("read the events of %s: %w", t.ID, err)
		}
		var latest int64
		for _, e := range events {
			if e.Kind == "task-status" {
				latest = e.Seq
			}
		}
		if seen, ok := offered[t.ID]; ok && latest <= seen {
			continue
		}
		offered[t.ID] = latest
		if !slices.Contains(goals, t.GoalID) {
			goals = append(goals, t.GoalID)
		}
	}
	return goals, nil
}

// runWatchedGoals lists the goals watchedGoals lists that have a task in a published status or one queued
// to publish (approved and verified), or keeper work queued or running. A goal with only verified tasks that wait for review
// (publish = "manual") lands only once someone publishes it, so `mill run` does not wait for it.
func runWatchedGoals(ctx context.Context, s *store.Store) ([]store.Goal, error) {
	goals, err := watchedGoals(ctx, s)
	if err != nil {
		return nil, err
	}
	working, err := keeperWorkTasks(ctx, s)
	if err != nil {
		return nil, err
	}
	var out []store.Goal
	for _, g := range goals {
		if store.GoalClosed(g.Status) {
			continue
		}
		tasks, err := s.GoalTasks(ctx, g.ID)
		if err != nil {
			return nil, fmt.Errorf("list the tasks of goal %s: %w", g.ID, err)
		}
		if slices.ContainsFunc(tasks, func(t store.Task) bool {
			return store.IsPublished(t.Status) || (t.Status == store.TaskVerified && t.Approved) || working[t.ID]
		}) {
			out = append(out, g)
		}
	}
	return out, nil
}

// allLanded reports whether every task of goal has landed or was dropped, and one has landed:
// the goal lands at the next sync.
func allLanded(ctx context.Context, s *store.Store, goal string) (bool, error) {
	tasks, err := s.GoalTasks(ctx, goal)
	if err != nil {
		return false, fmt.Errorf("list the tasks of goal %s: %w", goal, err)
	}
	landed := false
	for _, t := range tasks {
		if !store.Finished(t.Status) {
			return false, nil
		}
		landed = landed || t.Status == store.TaskLanded
	}
	return landed, nil
}

// operatorBlockedGoals lists the goals of goals that wait for the operator: blocked, or with a
// blocked or failed task while none of their tasks runs (the rest are done or depend on the
// blocked ones). A goal that is not in the store is left out: the scheduler reports it.
func operatorBlockedGoals(ctx context.Context, s *store.Store, goals []string) ([]string, error) {
	if len(goals) == 0 {
		return nil, nil
	}
	all, err := s.ListGoals(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the goals: %w", err)
	}
	var out []string
	for _, g := range all {
		if !slices.Contains(goals, g.ID) || g.Status == store.GoalDraft || store.GoalClosed(g.Status) {
			continue
		}
		tasks, err := s.GoalTasks(ctx, g.ID)
		if err != nil {
			return nil, fmt.Errorf("list the tasks of goal %s: %w", g.ID, err)
		}
		// A goal whose tasks are all dropped or landed has nothing left to do, whatever its status says.
		if len(tasks) > 0 && !slices.ContainsFunc(tasks, func(t store.Task) bool { return !store.Finished(t.Status) }) {
			continue
		}
		if g.Status == store.GoalBlocked {
			out = append(out, g.ID)
			continue
		}
		stuck := slices.ContainsFunc(tasks, func(t store.Task) bool {
			return t.Status == store.TaskBlocked || t.Status == store.TaskFailed
		})
		running := slices.ContainsFunc(tasks, func(t store.Task) bool { return t.Status == store.TaskRunning })
		if stuck && !running {
			out = append(out, g.ID)
		}
	}
	return out, nil
}

// blockedGoalLines are the lines that say why the blocked goals wait: blockedWaitLine for the
// goals with a block only the operator clears (a blocked goal without a blocked or failed task
// counts as one), then for each goal whose blocks all clear themselves "Goal X is blocked;
// <task> <what clears it>; ...".
func blockedGoalLines(ctx context.Context, s *store.Store, goals []string) ([]string, error) {
	var operator, lines []string
	for _, g := range goals {
		tasks, err := s.GoalTasks(ctx, g)
		if err != nil {
			return nil, fmt.Errorf("list the tasks of goal %s: %w", g, err)
		}
		var clears []string
		self := true
		for _, t := range tasks {
			if t.Status != store.TaskBlocked && t.Status != store.TaskFailed {
				continue
			}
			br, err := s.GetBranch(ctx, t.ID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, fmt.Errorf("read the branch of %s for what clears its block: %w", t.ID, err)
			}
			c := blockclear.Of(t, br)
			self = self && blockclear.SelfClearing(c)
			clears = append(clears, t.ID+" "+blockclear.Describe(c))
		}
		if !self || len(clears) == 0 {
			operator = append(operator, g)
			continue
		}
		lines = append(lines, fmt.Sprintf("Goal %s is blocked; %s.", g, strings.Join(clears, "; ")))
	}
	if len(operator) > 0 {
		lines = append([]string{blockedWaitLine(operator)}, lines...)
	}
	return lines, nil
}

// blockedWaitLine says that the run waits for the operator to retry the blocked goals.
func blockedWaitLine(goals []string) string {
	what := "<goal>"
	if len(goals) == 1 {
		what = goals[0]
	}
	return fmt.Sprintf("%s %s %s blocked; waiting for the operator: run mill run %s --retry-blocked to retry.",
		pick(len(goals), "Goal", "Goals"), strings.Join(goals, ", "), pick(len(goals), "is", "are"), what)
}

// pick returns one when n is 1 and many otherwise.
func pick(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// readyGoals lists the goals with a pending task the scheduler would start (readyTasks).
func readyGoals(ctx context.Context, s *store.Store, sc *runScope, watched []string) ([]string, error) {
	tasks, err := readyTasks(ctx, s, sc, watched)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, t := range tasks {
		if !slices.Contains(out, t.GoalID) {
			out = append(out, t.GoalID)
		}
	}
	return out, nil
}

// readyTasks lists the pending tasks the scheduler would start (readyPendingTasks) in the goals
// the run looks in (runScope.lookGoals with watched, the goals the run watches).
func readyTasks(ctx context.Context, s *store.Store, sc *runScope, watched []string) ([]store.Task, error) {
	ids, err := sc.lookGoals(ctx, s, watched)
	if err != nil {
		return nil, err
	}
	var out []store.Task
	for _, id := range ids {
		ready, err := readyPendingTasks(ctx, s, id)
		if err != nil {
			return nil, err
		}
		out = append(out, ready...)
	}
	return out, nil
}

// runAddedTasks runs the ready pending tasks found while watching: those of the run's scope
// (goal and the goals joined to it), or with goal "" those of every approved goal. A goal that ends blocked is reported with what to do next and code is
// ExitNotVerified; watching goes on. again is false when the run failed or the login expired;
// code is then the exit code of the run.
func runAddedTasks(ctx context.Context, rs runScheduler, goal string) (code int, again bool) {
	env := rs.env
	res, err := rs.run(ctx, goal)
	var authErr *scheduler.AuthError
	if errors.As(err, &authErr) {
		fmt.Fprintf(env.Stdout, "%v\n", authErr)
		return ExitNotVerified, false
	}
	if err != nil {
		what, retry := "the approved goals", "mill run"
		if goal != "" {
			what, retry = goal, "mill run "+goal
		}
		fmt.Fprintf(env.Stderr, "mill run: running the new tasks of %s failed: %v; fix the cause, then run `%s`\n", what, err, retry)
		return ExitError, false
	}
	code = ExitOK
	for _, g := range res.Goals {
		if g.Status == store.GoalDone || ctx.Err() != nil {
			continue
		}
		fmt.Fprintf(env.Stdout, "Blocked: %s\n", g.Reason)
		if err := printBlockedNext(context.WithoutCancel(ctx), env, rs.s, g.GoalID); err != nil {
			fmt.Fprintf(env.Stderr, "mill run: %v\n", err)
		}
		code = ExitNotVerified
	}
	return code, true
}

// readyPendingTasks lists the pending tasks of goal whose dependencies are all done: those the
// scheduler would start.
func readyPendingTasks(ctx context.Context, s *store.Store, goal string) ([]store.Task, error) {
	tasks, err := s.GoalTasks(ctx, goal)
	if err != nil {
		return nil, err
	}
	var out []store.Task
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
			return nil, err
		}
		ready := true
		for _, d := range deps {
			if !store.Done(status[d]) {
				ready = false
			}
		}
		if ready {
			out = append(out, t)
		}
	}
	return out, nil
}

// runPublisher runs a task with the pipeline and, when it ends verified, drains the approval
// queue for it (publish = "auto"): the task publishes at once when its dependencies allow it
// and otherwise stays approved and queued. Its approved dependents queued behind it are
// drained too, so a republished parent lets them follow. A task that conflicts with the base
// branch is moved onto it, resolving the conflict, and published in the same drain. One the
// drain leaves waiting only because a landed dependency's branch is still its base is moved
// onto the base at once, as `mill sync` does, and drained again.
type runPublisher struct {
	run    func(ctx context.Context, taskID string) (pipeline.Outcome, error)
	env    Env
	p      *pipeline.Pipeline // runs the resolver of a move that stops on a conflict
	worker claimwork.Worker   // under the scheduler's claimer, which holds the task's claim
	// mu lets one drain run at a time: drains share the claimer, so claims do not keep two
	// drains of one dependent apart.
	mu sync.Mutex
}

// runReach returns the reachability check of a run: env.Reach, or a probe of the API hosts of
// the configured runners and of the git remote.
func runReach(env Env, paths project.Paths, cfg config.Config) func(context.Context) error {
	if env.Reach != nil {
		return env.Reach
	}
	var names []string
	for _, role := range config.RunnerRoles {
		names = append(names, cfg.Runner.KindFor(role))
	}
	return reach.Probe{Hosts: reach.APIHosts(names), Dir: paths.Root, Remote: cfg.Remote}.Check
}

// drainOnReachable returns the function the scheduler calls when the run's unreachable hold
// ends: it drains the approval queue of the run's goals, so a task left approved is published
// without the operator. Nil when the run does not auto-publish.
func (r *runPublisher) drainOnReachable(goal string, goals []string) func(context.Context) error {
	if r == nil {
		return nil
	}
	return func(ctx context.Context) error {
		// The scheduler's loop calls this: a drain that holds mu may be waiting for a gate command
		// only that loop can start, so the loop never waits for the drain.
		if !r.mu.TryLock() {
			r.worker.Logf("origin is reachable again while a task is being published; the next keeper pass (or `mill sync`) publishes the other approved tasks")
			return nil
		}
		defer r.mu.Unlock()
		w := r.worker
		scope := goals
		if goal != "" {
			scope = append([]string{goal}, goals...)
		}
		if len(scope) == 0 {
			scope = []string{""}
		}
		var errs error
		for _, g := range scope {
			res, err := approvalq.Drain(ctx, approvalq.Options{Store: w.Store, Cfg: w.Cfg, Worker: &w, Goal: g, Out: w.Out})
			for _, p := range res.Published {
				w.Logf("published %s as %s (draft PR)", p.TaskID, p.Ref)
			}
			if err != nil {
				errs = errors.Join(errs, fmt.Errorf("publishing the approved tasks of %q after the origin became reachable: %w; run `mill sync` to publish them", g, err))
			}
		}
		return errs
	}
}

// runMoveHook, when set (by tests only), is called before moveAndPublish moves task id onto its
// base; an error it returns is the move's.
var runMoveHook func(id string) error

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
	ms := &moveSlot{id: id, slot: pipeline.AgentSlotFrom(ctx)}
	moved := map[string]string{} // what a drain moved each task onto
	drain := func(ids []string) (approvalq.Result, error) {
		return approvalq.Drain(ctx, approvalq.Options{Store: w.Store, Cfg: w.Cfg, Worker: &w, Goal: goal,
			TaskIDs: ids, Out: w.Out, CallerMoves: true,
			Move: func(ctx context.Context, t store.Task) error {
				rv := &taskmove.Resolver{Pipeline: r.p, Out: w.Out, Who: w.Who, TryAgent: ms.tryAgent}
				mr, err := taskmove.Move(ms.context(ctx), w.Store, w.Cfg, w.Paths, t, rv)
				if err == nil && !mr.UpToDate {
					moved[t.ID] = mr.Onto
				}
				return err
			}})
	}
	res, err := drain(append([]string{id}, ids...))
	for _, u := range res.Unreachable {
		if u.TaskID == id {
			// The task stays approved and queued: the scheduler holds the run until the
			// origin is reachable again and OnReachable publishes it.
			out.Unreachable, out.Reason = true, "unreachable: "+u.Err
		}
	}
	for _, p := range res.Published {
		if onto := moved[p.TaskID]; onto != "" {
			logf("moved %s onto %s; published as %s (draft PR)", p.TaskID, onto, p.Ref)
			continue
		}
		logf("published %s as %s (draft PR)", p.TaskID, p.Ref)
	}
	var moves []approvalq.Waiting
	for _, q := range res.Waiting {
		if q.MoveOnto != "" {
			moves = append(moves, q)
			continue
		}
		if onto := moved[q.TaskID]; onto != "" {
			logf("moved %s onto %s; queued %s; %s", q.TaskID, onto, q.TaskID, q.Reason)
			continue
		}
		logf("queued %s; %s", q.TaskID, q.Reason)
	}
	if err != nil {
		logf("%s: auto-publish failed: %v; run `mill sync` to publish it", id, err)
	}
	if len(moves) > 0 && err == nil {
		r.moveAndPublish(ctx, w, goal, moves, ms, drain)
		// The move may have blocked the task (a conflict its resolver could not settle).
		if t, gerr := w.Store.GetTask(ctx, id); gerr == nil && t.Status == store.TaskBlocked {
			out.Status, out.Reason = t.Status, t.Reason
		}
	}
	return out, nil
}

// moveAndPublish moves the tasks of goal in moves onto their base, as `mill sync` does, and
// drains them again so they publish now. It runs under the scheduler's claimer, which holds
// the task runTask runs; ms gives that task's resolver the agent slot the task holds and any
// other task none. A failed move leaves the tasks approved and queued for the next merge check.
func (r *runPublisher) moveAndPublish(ctx context.Context, w claimwork.Worker, goal string, moves []approvalq.Waiting, ms *moveSlot,
	drain func([]string) (approvalq.Result, error)) {
	logf := w.Logf
	onto := map[string]string{}
	var ids []string
	for _, m := range moves {
		onto[m.TaskID] = m.MoveOnto
		ids = append(ids, m.TaskID)
	}
	failed := func(id, what string) {
		logf("%s: moving it onto %s failed: %s; the next merge check retries, it stays approved and queued", id, onto[id], what)
	}
	var err error
	if runMoveHook != nil {
		for _, id := range ids {
			err = errors.Join(err, runMoveHook(id))
		}
	}
	var sr syncer.Result
	if err == nil {
		// No drain of the approval queue and no CI status query: the caller's drain publishes.
		sr, err = syncer.Sync(ms.context(ctx), syncer.Options{
			Store: w.Store, Cfg: w.Cfg, Paths: w.Paths, Host: r.p.Host, Out: w.Out, Stderr: r.env.Stderr, Now: r.env.now,
			Home: r.env.Home, Claimer: w.Claimer, Goal: goal, SkipCIStatus: true,
			MaxParallelGates: w.Cfg.MaxParallelGates, Pipeline: r.p, TryAgent: ms.tryAgent,
		})
	}
	if err != nil {
		msg := strings.Join(strings.Fields(err.Error()), " ")
		for _, id := range ids {
			failed(id, msg)
		}
		return
	}
	left := map[string]string{}
	for _, b := range sr.Busy {
		left[b.TaskID] = "busy (" + b.Doing + ")"
	}
	for _, sk := range sr.Skipped {
		left[sk.TaskID] = sk.Reason
	}
	res, err := drain(ids)
	for _, p := range res.Published {
		logf("moved %s onto %s; published as %s (draft PR)", p.TaskID, onto[p.TaskID], p.Ref)
	}
	for _, q := range res.Waiting {
		if q.MoveOnto != "" {
			why := left[q.TaskID]
			if why == "" {
				why = "its branch is still based on a landed dependency's"
			}
			failed(q.TaskID, why)
			continue
		}
		logf("moved %s onto %s; queued %s; %s", q.TaskID, onto[q.TaskID], q.TaskID, q.Reason)
	}
	if err != nil {
		logf("%s: auto-publish after the move failed: %v; run `mill sync` to publish it", strings.Join(ids, ", "), err)
	}
}

// moveSlot hands the agent slot of task id, which runTask runs, to the resolver of id's move.
// runTask runs inside the scheduler's agent slot of id, held again by its verifier after the
// gate, so id holds it now; the scheduler releases it when runTask returns. Used under
// runPublisher.mu, where waiting for a slot could deadlock with max_parallel=1.
type moveSlot struct {
	id     string
	slot   pipeline.AgentSlot
	handed bool
}

// tryAgent hands the slot out once, to id, without waiting. Every other request (another task
// of the goal, or a second one) gets none: that task is left to the next merge check.
func (m *moveSlot) tryAgent(taskID string) (release func(), ok bool) {
	if taskID != m.id || m.handed || !holdsSlot(m.slot) {
		return nil, false
	}
	m.handed = true
	return func() {}, true
}

// context is ctx for a move: its agents keep the slot throughout (keptSlot).
func (m *moveSlot) context(ctx context.Context) context.Context {
	return pipeline.WithAgentSlot(ctx, keptSlot{m.slot})
}

// holdsSlot reports whether slot is held, without waiting: Acquire returns at once for a held
// slot, and with a done context it does not wait for a free one (it takes one only if free).
func holdsSlot(slot pipeline.AgentSlot) bool {
	done, cancel := context.WithCancel(context.Background())
	cancel()
	return slot.Acquire(done) == nil
}

// keptSlot is the agent slot of a move runTask runs: the task holds slot throughout, so the
// move's resolver and verifier neither give it up (to wait for a budget or a gate) nor wait
// to take it back. Pauses reach the scheduler's slots.
type keptSlot struct{ slot pipeline.AgentSlot }

func (keptSlot) Acquire(context.Context) error { return nil }
func (keptSlot) Release()                      {}

// PauseAgents implements pipeline.AgentPauser.
func (k keptSlot) PauseAgents() {
	if p, ok := k.slot.(pipeline.AgentPauser); ok {
		p.PauseAgents()
	}
}

// PauseRunner implements pipeline.RunnerPauser.
func (k keptSlot) PauseRunner(name string) {
	switch p := k.slot.(type) {
	case pipeline.RunnerPauser:
		p.PauseRunner(name)
	case pipeline.AgentPauser:
		p.PauseAgents()
	}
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
		case store.IsPublished(t.Status) || t.Status == store.TaskLanded ||
			(t.Status == store.TaskVerified && t.Approved):
			some = true
		case t.Status == store.TaskDropped:
		default:
			return false, nil
		}
	}
	return some, nil
}

// reprepareTask moves task t, put back to pending by --retry-blocked or held for a flaky gate
// (claimwork.FlakyHeld) and retried, onto its current base with the resolver
// (taskmove.Move). A task a restack blocked (t.RestackBlockedFrom) gets the status it had
// back, a published one re-published (as `mill task rebase` does), instead of staying pending;
// when that fails it stays a restack block (a held task stays held, at the head it was moved
// to), so a later keep or retry tries again. The caller holds the task's claim.
func reprepareTask(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, rv *taskmove.Resolver, t store.Task) error {
	from := t.RestackBlockedFrom
	if from == "" {
		_, err := taskmove.Move(ctx, s, cfg, paths, t, rv)
		return err
	}
	block := s.BlockRestack
	if claimwork.RestackBlocked(t) {
		br, err := s.GetBranch(ctx, t.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if claimwork.FlakyHeld(t, br) {
			block = s.HoldAgain
		}
	}
	// Block it as a restack block again: a failed move then keeps it one, and the restore
	// finds it.
	if err := s.BlockRestack(ctx, t.ID, from, rv.Who+": restacking onto its current base"); err != nil {
		return err
	}
	t, err := s.GetTask(ctx, t.ID)
	if err != nil {
		return err
	}
	mr, err := taskmove.Move(ctx, s, cfg, paths, t, rv)
	var be *taskmove.BlockedError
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
	reason := fmt.Sprintf("%s: rebasing onto its current base failed: %v; run `mill run --retry-blocked` to try again", rv.Who, err)
	if berr := block(ctx, t.ID, from, reason); berr != nil {
		return errors.Join(err, berr)
	}
	return err
}

// publishBlocked reports whether t is blocked because publishing its approved attempt failed
// (store.BlockPublish).
func publishBlocked(t store.Task) bool {
	return t.Status == store.TaskBlocked && t.PublishBlocked > 0 && t.HeldBy == ""
}

// republishBlocked retries the publish-blocked task t without a new attempt: it moves it onto
// its current base with the resolver (taskmove.Move), gives it its approval back and drains the
// approval queue for it (publishRestored), as `mill task rebase` does. It returns nil when the
// task was published, landed or is queued behind a dependency. After a failed move or publish
// the task stays publish-blocked with the new reason. The caller holds the task's claim as
// claimer.
func republishBlocked(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, claimer store.Claimer, rv *taskmove.Resolver, t store.Task) error {
	mr, err := taskmove.Move(ctx, s, cfg, paths, t, rv)
	if err != nil {
		keepPublishBlock(ctx, env, s, t, err)
		// A move that a budget stopped has recorded that budget as what clears the block.
		var be *taskmove.BlockedError
		budgetStopped := errors.As(err, &be) && be.BudgetRef != ""
		err = fmt.Errorf("moving %s to publish it failed: %w; run `mill task retry %s` to try again", t.ID, err, t.ID)
		if now, gerr := s.GetTask(context.WithoutCancel(ctx), t.ID); gerr != nil {
			return errors.Join(err, gerr)
		} else if publishBlocked(now) && !budgetStopped {
			if cerr := recordPublishClear(ctx, s, t.ID, "", err.Error(), ""); cerr != nil {
				return errors.Join(err, cerr)
			}
		}
		return err
	}
	if !mr.UpToDate {
		fmt.Fprintf(env.Stdout, "%s: moved onto %s (%s) to publish it\n", t.ID, mr.Onto, strx.ShortN(mr.OntoSHA, 10))
	}
	// publishRestored prints why it failed as its last message: keep that for the error.
	var errb bytes.Buffer
	penv := env
	penv.Stderr = &errb
	code := publishRestored(ctx, penv, s, cfg, paths, claimer, rv.Who, t)
	warnings, msg := errb.String(), ""
	if code != ExitOK {
		prefix := "mill " + rv.Who + ": "
		if i := strings.LastIndex("\n"+warnings, "\n"+prefix); i >= 0 {
			warnings, msg = warnings[:i], strings.TrimSpace(warnings[i+len(prefix):])
		}
	}
	if warnings != "" {
		fmt.Fprint(env.Stderr, warnings)
	}
	if code == ExitOK {
		return nil
	}
	if msg == "" {
		msg = fmt.Sprintf("publishing %s failed; run `mill task show %s`", t.ID, t.ID)
	}
	err = errors.New(msg)
	now, gerr := s.GetTask(context.WithoutCancel(ctx), t.ID)
	if gerr != nil {
		return errors.Join(err, gerr)
	}
	// A failure before the drain, e.g. no host, leaves the old reason.
	if publishBlocked(now) {
		cause, reason := now.PublishBlockCause, now.Reason
		if !strings.Contains(msg, strings.TrimSpace(now.Reason)) {
			// Only the reason changes: the cause stays the one the block has, which is base-moved when
			// the drain's publish was refused that way.
			reason = msg
			if berr := s.BlockPublishCause(context.WithoutCancel(ctx), t.ID, t.PublishBlocked, msg, cause); berr != nil {
				return errors.Join(err, berr)
			}
		}
		if cerr := recordPublishClear(ctx, s, t.ID, cause, reason+" "+msg, mr.OntoSHA); cerr != nil {
			return errors.Join(err, cerr)
		}
	}
	return err
}

// recordPublishClear records what clears the publish block of task id (see blockClearOfPublish).
func recordPublishClear(ctx context.Context, s *store.Store, id, cause, text, baseTip string) error {
	if err := s.SetBlockClear(context.WithoutCancel(ctx), id, blockClearOfPublish(cause, text, baseTip)); err != nil {
		return fmt.Errorf("record what clears the publish block of %s: %w", id, err)
	}
	return nil
}

// blockClearOfPublish is the condition that clears a publish block with cause whose failure reads
// text: base-moved (at the base tip seen) when the publish was refused because the base moved,
// reachable (a free retry) when the remote or the status hook's API could not be reached,
// operator otherwise.
func blockClearOfPublish(cause, text, baseTip string) store.BlockClear {
	switch {
	case cause == store.PublishBlockBaseMoved:
		return store.BlockClear{Kind: store.ClearBaseMoved, Ref: baseTip}
	case reach.Unreachable(text), prStateUnanswered(text):
		return store.BlockClear{Kind: store.ClearReachable, Free: true}
	}
	return store.BlockClear{Kind: store.ClearOperator}
}

// prStateUnanswered reports whether text says the status hook's pr-state query exited non-zero
// or timed out: the hook could not reach its forge API (gh prints "error connecting to
// api.github.com", which names no network failure reach.Unreachable knows). A hook that answered
// with a document mill cannot read is not one: that needs the operator.
func prStateUnanswered(text string) bool {
	return prStateUnansweredRe.MatchString(text)
}

// prStateUnansweredRe matches the error of a status hook pr-state query (internal/hook) that
// exited non-zero or timed out, e.g. "status hook (pr-state) for branch review/a failed (exit 1)".
var prStateUnansweredRe = regexp.MustCompile(`status hook \(` + regexp.QuoteMeta(hook.EventPRState) + `\) for branch \S+ (failed \(exit -?\d+\)|timed out after )`)

// alreadyRunningMessage says what the scheduler holding the lock (pid, limited to sc) does
// for a run asking for goal ("" for every approved goal), and what to do instead. A goal
// joined to a goal-limited run counts as one it runs.
func alreadyRunningMessage(pid int, sc runlock.Scope, goal string) string {
	head := fmt.Sprintf("a scheduler is already running for this repository (pid %d)", pid)
	goals := sc.Goals()
	what := pick(len(goals), "goal ", "goals ") + strings.Join(goals, ", ")
	switch {
	case sc.Goal != "" && goal != "" && sc.Covers(goal):
		return fmt.Sprintf("%s for %s; it is already running this goal and picks up its new tasks, follow it with `mill watch`", head, what)
	case sc.Goal != "" && goal != "":
		return fmt.Sprintf("%s for %s only; goal %s runs after it ends (or start `mill run` without a goal then, which runs every approved goal); follow it with `mill watch`", head, what, goal)
	case sc.Goal != "":
		return fmt.Sprintf("%s for %s only; this run starts after it ends; follow it with `mill watch`", head, what)
	case sc.Task != "":
		return fmt.Sprintf("%s for task %s only; other work runs after it ends; follow it with `mill watch`", head, sc.Task)
	case goal != "":
		return fmt.Sprintf("%s; it runs every approved goal, so it already covers goal %s, and picks up newly approved goals and queued tasks, follow it with `mill watch`", head, goal)
	}
	return head + "; it picks up newly approved goals and queued tasks, follow it with `mill watch`"
}

// acquireScheduler makes this process the repository's single scheduler: it takes the run
// lock, then repairs what a killed run left behind. When it fails it prints why and returns a
// nil release with the exit code; otherwise call release when the run ends, and lock is the
// held lock (to join goals to the run). goal is the goal this run is limited to, "" for every
// approved goal; the lock records it.
func acquireScheduler(ctx context.Context, env Env, goal string, paths project.Paths, s *store.Store, prices map[string]price.Rates, tmuxBin string, attemptTimeout time.Duration) (release func(), lock *runlock.Lock, code int) {
	dead, wasDead, err := runlock.Dead(paths.RunLock)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill run: %v\n", err)
		return nil, nil, ExitError
	}
	lock, err = runlock.AcquireScoped(paths.RunLock, runlock.Scope{Goal: goal, Log: env.getenv("MILL_RUN_LOG")})
	if err != nil {
		if pid, sc, held, herr := runlock.Holder(paths.RunLock); herr == nil && held {
			fmt.Fprintf(env.Stderr, "mill run: %s\n", alreadyRunningMessage(pid, sc, goal))
		} else {
			fmt.Fprintf(env.Stderr, "mill run: %v\n", err)
		}
		return nil, nil, ExitError
	}
	release = func() {
		if err := lock.Release(); err != nil {
			fmt.Fprintf(env.Stderr, "mill run: %v\n", err)
		}
	}
	if wasDead {
		what := "every goal"
		if goals := dead.Scope.Goals(); len(goals) > 0 {
			what = strings.Join(goals, ", ")
		} else if dead.Scope.Task != "" {
			what = "task " + dead.Scope.Task
		}
		fmt.Fprintf(env.Stdout, "mill run: the previous run of %s (pid %d) stopped at %s without releasing its lock; starting a new run\n", what, dead.PID, dead.LastWrite.UTC().Format(time.RFC3339))
	}
	fail := func(err error) (func(), *runlock.Lock, int) {
		release()
		fmt.Fprintf(env.Stderr, "mill run: %v\n", err)
		return nil, nil, ExitError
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
	return release, lock, ExitOK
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

// restartAgentGOOS is the system `mill run` checks before it manages the restart-at-login
// agent, which only macOS has.
var restartAgentGOOS = launchagent.GOOS

// restartAgentExec makes the Launchctl of the restart-at-login agent from the launchctl found
// on PATH.
var restartAgentExec = launchagent.Exec

// restartAtLoginEnv is set in the environment of the program the restart-at-login agent
// starts. launchd starts the agent as soon as `mill run` loads it: that `mill run` then sees
// the live run and does nothing.
const restartAtLoginEnv = "MILL_RESTART_AT_LOGIN"

// restartAgent returns the launchd agent of the repository when restart_at_login is on and the
// system is macOS. launchctl is found through env.LookPath; a test binary that injects none
// gets no agent, so no test reaches the real launchctl.
func restartAgent(env Env, paths project.Paths, cfg config.Config) (launchagent.Agent, bool) {
	if !cfg.RestartAtLogin || restartAgentGOOS != "darwin" || (env.LookPath == nil && testing.Testing()) {
		return launchagent.Agent{}, false
	}
	home := env.Home
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil || h == "" {
			fmt.Fprintf(env.Stderr, "mill run: restart_at_login: find the home directory: %v; set HOME, then run `mill run` again to install the agent\n", err)
			return launchagent.Agent{}, false
		}
		home = h
	}
	sum := sha256.Sum256([]byte(paths.Root))
	a := launchagent.Agent{Home: home, Label: "com.github.msidorkevich.mill.run." + hex.EncodeToString(sum[:6]),
		UID: os.Getuid(), Dir: paths.Root, Log: filepath.Join(paths.Runs, "restart-at-login.log")}
	a.Env = append(a.Env, restartAtLoginEnv+"=1")
	for _, k := range []string{"PATH", "MILL_DB", "XDG_DATA_HOME"} {
		if v := env.getenv(k); v != "" {
			a.Env = append(a.Env, k+"="+v)
		}
	}
	a.Launchctl = func(ctx context.Context, args ...string) (string, int, error) {
		path, err := env.lookPath("launchctl")
		if err != nil {
			return "", -1, err
		}
		return restartAgentExec(path)(ctx, args...)
	}
	return a, true
}

// restartGoals lists the goals of the repository that hold work not done yet. The agent covers
// all of them, not only the goal of the run that installs it: one agent per repository
// restarts every goal an earlier run left unfinished.
func restartGoals(ctx context.Context, s *store.Store) ([]string, error) {
	goals, err := s.ListGoals(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the goals: %w", err)
	}
	var out []string
	for _, g := range goals {
		tasks, err := s.GoalTasks(ctx, g.ID)
		if err != nil {
			return nil, fmt.Errorf("list the tasks of goal %s: %w", g.ID, err)
		}
		if unfinishedWork(tasks) {
			out = append(out, g.ID)
		}
	}
	return out, nil
}

// syncRestartAgent installs or updates the restart-at-login agent with `mill run <goal>
// --retry-blocked` when one goal of the repository holds unfinished work, `mill run
// --retry-blocked` (every goal) when several do, and removes it when none does. A failure is
// printed on stderr; the run goes on without the agent.
func syncRestartAgent(ctx context.Context, env Env, s *store.Store, a launchagent.Agent) {
	goals, err := restartGoals(ctx, s)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill run: restart_at_login: %v; the agent is not updated, the run goes on\n", err)
		return
	}
	if len(goals) == 0 {
		if err := launchagent.Remove(ctx, a); err != nil {
			fmt.Fprintf(env.Stderr, "mill run: restart_at_login: %v\n", err)
		}
		return
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill run: restart_at_login: find the mill executable: %v; the agent is not installed, the run goes on\n", err)
		return
	}
	argv := []string{exe, "run"}
	if len(goals) == 1 {
		argv = append(argv, goals[0])
	}
	argv = append(argv, "--retry-blocked")
	if err := launchagent.Install(ctx, a, argv); err != nil {
		fmt.Fprintf(env.Stderr, "mill run: restart_at_login: %v; the run goes on without restarting at login\n", err)
	}
}

// removeLandedRestartAgent removes the restart-at-login agent as the run ends when no goal of
// the repository holds unfinished work any more. ok is false when that failed (printed on
// stderr).
func removeLandedRestartAgent(ctx context.Context, env Env, s *store.Store, a launchagent.Agent) (ok bool) {
	goals, err := restartGoals(ctx, s)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill run: restart_at_login: %v; the agent is left installed, the next `mill run` removes it once the goals have landed\n", err)
		return false
	}
	if len(goals) > 0 {
		return true
	}
	if err := launchagent.Remove(ctx, a); err != nil {
		fmt.Fprintf(env.Stderr, "mill run: restart_at_login: %v\n", err)
		return false
	}
	return true
}
