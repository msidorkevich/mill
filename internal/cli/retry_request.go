package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// requestRetryWhileHeld handles `mill run [<goal>] --retry-blocked` while another scheduler
// holds the repository's run lock. When the holder's scope covers goal ("" for every goal) it
// records a retry request the running scheduler applies (store.RequestRetry) and prints so;
// when it does not, it refuses, saying the retry runs after that scheduler ends. handled is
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
	if !retryCovered(sc, goal) {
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
	if _, err := s.RequestRetry(ctx, goal); err != nil {
		fmt.Fprintf(env.Stderr, "mill run: %v\n", err)
		return true, ExitError
	}
	// The retry is recorded here, once; the scheduler applying the request records nothing.
	recordRunOps(ctx, env, s, "run", store.OpRetry, retried)
	fmt.Fprintln(env.Stdout, retryRequestedLine(pid, goal))
	return true, ExitOK
}

// retryCovered reports whether a scheduler limited to sc runs goal ("" for every goal): one
// started for that goal, or one started for every goal.
func retryCovered(sc runlock.Scope, goal string) bool {
	if sc.Goal == "" && sc.Task == "" {
		return true
	}
	return goal != "" && sc.Goal == goal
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
	if sc.Goal != "" {
		return fmt.Sprintf("%s for goal %s only; it does not retry %s: run %s after it ends; follow it with `mill watch`", head, sc.Goal, what, again)
	}
	return fmt.Sprintf("%s for task %s only; it does not retry %s: run %s after it ends; follow it with `mill watch`", head, sc.Task, what, again)
}

// requestedRetryGoals lists the goals of the pending retry requests a scheduler run of goal
// ("" for every goal) consumes, as the scheduler matches them; "" in the list stands for every
// goal.
func requestedRetryGoals(ctx context.Context, s *store.Store, goal string) ([]string, error) {
	reqs, err := s.RetryRequests(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	seen := map[string]bool{}
	for _, r := range reqs {
		if goal != "" && r.GoalID != goal {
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
