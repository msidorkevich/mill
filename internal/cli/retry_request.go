package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/joinrun"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// requestRetryWhileHeld handles `mill run [<goal>] --retry-blocked` while another scheduler
// holds the repository's run lock. It records a retry request the running scheduler applies
// (store.RequestRetry) and prints so; a goal outside the holder's goals also joins its run
// (joinrun.Request). It refuses when the holder runs one task or is finishing, and a retry of
// every goal when the holder is limited to goals. handled is
// false when no scheduler holds the lock: the run then goes on as usual.
func requestRetryWhileHeld(ctx context.Context, env Env, s *store.Store, paths project.Paths, goal string) (handled bool, code int) {
	pid, sc, held, err := runlock.Holder(paths.RunLock)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill run: probing the run lock failed: %v; nothing was retried; fix the cause and run the command again\n", err)
		return true, ExitError
	}
	if !held {
		return false, ExitOK
	}
	covered := retryCovered(sc, goal)
	if !covered && (goal == "" || sc.Task != "") {
		fmt.Fprintf(env.Stderr, "mill run: %s\n", retryRefusedMessage(pid, sc, goal))
		return true, ExitError
	}
	if goal != "" {
		// An unknown goal or one of another repository is refused now, not by the scheduler.
		if _, err := s.GetGoal(ctx, goal); err != nil {
			fmt.Fprintf(env.Stderr, "mill run: %v\n", err)
			return true, ExitError
		}
	}
	retried := runOpsGoals(ctx, env, s, "run", goal, retryWork(goal))
	req, err := s.RequestRetry(ctx, goal)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill run: %v\n", err)
		return true, ExitError
	}
	if !covered {
		// The run takes the goal up too. The retry is recorded first, so the run finds it when
		// it takes the goal; it is withdrawn when the run does not.
		o, err := joinrun.Request(ctx, s, paths, goal)
		if err != nil || (o.Kind != joinrun.Requested && o.Kind != joinrun.Covered) {
			_, werr := s.TakeRetryRequests(context.WithoutCancel(ctx), func(r store.RetryRequest) bool { return r.ID == req.ID })
			switch {
			case err != nil || werr != nil:
				err = errors.Join(err, werr)
			case o.Kind == joinrun.Free:
				return false, ExitOK // the run ended meanwhile
			case o.Kind == joinrun.Ending:
				err = fmt.Errorf("%s; add --retry-blocked to retry its tasks", joinrun.EndingLine(o, goal))
			case o.Kind == joinrun.TaskHeld:
				err = errors.New(retryRefusedMessage(o.Pid, o.Scope, goal))
			default:
				err = errors.New(o.Reason)
			}
			fmt.Fprintf(env.Stderr, "mill run: %v\n", err)
			return true, ExitError
		}
		pid = o.Pid
	}
	// The retry is recorded here, once; the scheduler applying the request records nothing.
	recordRunOps(ctx, env, s, "run", store.OpRetry, retried)
	fmt.Fprintln(env.Stdout, retryRequestedLine(pid, goal))
	return true, ExitOK
}

// foregroundFlag is the hidden flag of `mill run` that keeps --retry-blocked in this process.
// The detached child gets it, so it never starts a child of its own.
const foregroundFlag = "--foreground"

// startDetachedRetry starts `mill run goal --retry-blocked` detached through start, with the
// other flags set in fs, and prints its pid and log. An unknown goal or one of another
// repository is refused here, not only in the child's log.
func startDetachedRetry(ctx context.Context, env Env, s *store.Store, paths project.Paths, goal string, fs *flag.FlagSet,
	start func(exe, dir string, args []string, logPath, origin string) (int, error)) int {
	if _, err := s.GetGoal(ctx, goal); err != nil {
		fmt.Fprintf(env.Stderr, "mill run: %v\n", err)
		return ExitError
	}
	args := []string{"run", goal, "--retry-blocked"}
	fs.Visit(func(f *flag.Flag) {
		if f.Name != "retry-blocked" {
			args = append(args, "--"+f.Name+"="+f.Value.String())
		}
	})
	args = append(args, foregroundFlag)
	logPath := filepath.Join(paths.Runs, goal, "run-"+env.now().UTC().Format("20060102-150405")+".log")
	exe, err := os.Executable()
	var pid int
	if err == nil {
		pid, err = start(exe, paths.Root, args, logPath, store.OpOriginCLI)
	}
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill run: starting a detached `mill run %s --retry-blocked` failed: %v; run it in the foreground with `mill run %s`\n",
			goal, err, strings.Join(args[1:], " "))
		return ExitError
	}
	fmt.Fprintf(env.Stdout, "Started a detached run of %s (pid %d); log: %s. Follow it with mill watch %s or mill tui.\n", goal, pid, logPath, goal)
	return ExitOK
}

// retryCovered reports whether a scheduler limited to sc runs goal ("" for every goal): one
// started for that goal or that joined it, or one started for every goal.
func retryCovered(sc runlock.Scope, goal string) bool {
	return sc.Covers(goal)
}

// retryRequestedLine says that the scheduler pid takes up the retry of goal.
func retryRequestedLine(pid int, goal string) string {
	what := goal
	if goal == "" {
		what = "every goal it runs"
	}
	return fmt.Sprintf("retry requested: the running scheduler (pid %d) puts the blocked and failed tasks of %s back to pending and runs them; follow it with mill watch", pid, what)
}

// retryRefusedMessage says why the scheduler pid, limited to sc, does not retry goal ("" for
// every goal), and when the retry can run.
func retryRefusedMessage(pid int, sc runlock.Scope, goal string) string {
	head := fmt.Sprintf("a scheduler is already running for this repository (pid %d)", pid)
	again := "`mill run --retry-blocked`"
	what := "every goal"
	if goal != "" {
		again = fmt.Sprintf("`mill run %s --retry-blocked`", goal)
		what = "goal " + goal
	}
	if sc.Goal != "" && goal == "" {
		return fmt.Sprintf("%s for goal %s only; it does not retry %s: run %s after it ends (or `mill run %s --retry-blocked` now to retry goal %s); follow it with `mill watch`",
			head, sc.Goal, what, again, sc.Goal, sc.Goal)
	}
	return fmt.Sprintf("%s for task %s only; it does not retry %s: run %s after it ends; follow it with `mill watch`", head, sc.Task, what, again)
}

// requestedRetryGoals lists the goals of the pending retry requests a scheduler run of goals
// (nil for every goal) consumes, as the scheduler matches them; "" in the list stands for
// every goal.
func requestedRetryGoals(ctx context.Context, s *store.Store, goals []string) ([]string, error) {
	reqs, err := s.RetryRequests(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	seen := map[string]bool{}
	for _, r := range reqs {
		if goals != nil && !slices.Contains(goals, r.GoalID) {
			continue
		}
		if !seen[r.GoalID] {
			seen[r.GoalID] = true
			out = append(out, r.GoalID)
		}
	}
	return out, nil
}

// retryRequestTargets names the goals requestedRetryGoals listed.
func retryRequestTargets(goals []string) string {
	if slices.Contains(goals, "") {
		return "every goal"
	}
	return pick(len(goals), "goal ", "goals ") + strings.Join(goals, ", ")
}
