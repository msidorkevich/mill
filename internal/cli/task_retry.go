package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

const taskRetryUsage = "mill task retry <id>"

// runTaskRetry puts one blocked or failed task back to pending, leaving every other task of
// its goal as it is. A rejected task, or one held by a rejected dependency, is refused with
// the `mill review reopen` that releases it. A task held for a flaky gate never becomes pending:
// it is checked again at once (retryHeld), and one blocked by a failed publish is moved and
// published (republishBlocked).
func runTaskRetry(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "task retry")
	id, code, ok := goalArg(env, "task retry", taskRetryUsage, fs, args)
	if !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill task retry: %v\n", err)
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	claimer := store.NewClaimer("task retry")
	release, err := claimTasksAs(ctx, env, s, claimer, id)
	if err != nil {
		return fail(err)
	}
	defer release()
	t, err := s.GetTask(ctx, id)
	if err != nil {
		return fail(err)
	}
	if err := retryable(t); err != nil {
		return fail(err)
	}
	line, err := retryClaimed(ctx, env, s, cfg, paths, claimer, t, "task retry")
	if err != nil {
		return fail(err)
	}
	if line == "" {
		line = fmt.Sprintf("Retrying %s: back to pending. Next: %s", id, retryNext(id))
	}
	fmt.Fprintln(env.Stdout, line)
	return ExitOK
}

// retryable says why task t cannot be retried, nil when it can. A rejected task, or one held
// by a rejected dependency, is refused with the `mill review reopen` that releases it.
func retryable(t store.Task) error {
	id := t.ID
	switch {
	case t.HeldBy == id:
		return fmt.Errorf("task %s was rejected (%s): run `mill review reopen %s` to put it back to pending and release the tasks it holds; nothing was changed", id, t.Reason, id)
	case t.HeldBy != "":
		return fmt.Errorf("task %s is on hold because its dependency %s was rejected: run `mill review reopen %s` to release it; nothing was changed", id, t.HeldBy, t.HeldBy)
	case t.Status != store.TaskBlocked && t.Status != store.TaskFailed:
		return fmt.Errorf("task %s is %s: only a blocked or failed task is retried; nothing was changed", id, t.Status)
	}
	return nil
}

// retryClaimed retries task t, which retryable allows and whose claim the caller holds as
// claimer, as `mill task retry` does: it records the retry under command and puts the task back
// to pending, or, for a task held for a flaky gate, checks it again at once (retryHeld), or, for
// one blocked by a failed publish, moves and publishes it (retryPublishBlocked). line is what to
// print for a task retried at once, "" when the task is pending again.
func retryClaimed(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, claimer store.Claimer, t store.Task, command string) (line string, err error) {
	id := t.ID
	br, err := s.GetBranch(ctx, id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	recordTaskOps(ctx, env, s, command, store.OpRetry, id, "")
	rejected, err := verifierRejected(ctx, s, id)
	if err != nil {
		return "", err
	}
	if rejected {
		if err := s.RetryTask(ctx, id); err != nil {
			return "", err
		}
		return reverifyLine(id), nil
	}
	if publishBlocked(t) {
		return retryPublishBlocked(ctx, env, s, cfg, paths, claimer, t)
	}
	if claimwork.FlakyHeld(t, br) {
		status, err := retryHeld(ctx, env, s, cfg, paths, t)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s is %s again: its gate passed.", id, status), nil
	}
	if err := s.RetryTask(ctx, id); err != nil {
		return "", err
	}
	return "", nil
}

// retryPublishBlocked retries the publish-blocked task t as `mill run --retry-blocked` does
// (republishBlocked) and returns the line that says what became of it. The caller holds the
// task's claim as claimer.
func retryPublishBlocked(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, claimer store.Claimer, t store.Task) (string, error) {
	rv, err := newMoveResolver(env, "task retry", paths, cfg, s, env.Stdout)
	if err != nil {
		return "", err
	}
	if err := republishBlocked(ctx, env, s, cfg, paths, claimer, rv, t); err != nil {
		return "", err
	}
	now, err := s.GetTask(ctx, t.ID)
	if err != nil {
		return "", err
	}
	what := now.Status
	if now.Status == store.TaskVerified {
		what = "verified and approved, queued to publish"
	}
	return fmt.Sprintf("Retried %s without a new attempt: it is %s.", t.ID, what), nil
}

// verifierRejected reports whether the newest verifier verdict recorded for task id, at or after
// its last verified status, is a failure. Such a task is never given its verified status back
// or published by a retry: it goes back to pending (store.RetryTask), and its next attempt
// gets the verifier's findings. A verdict or status event that cannot be read is an error, so
// the retry fails instead of guessing.
func verifierRejected(ctx context.Context, s *store.Store, id string) (bool, error) {
	evs, err := s.TaskEvents(ctx, id)
	if err != nil {
		return false, fmt.Errorf("read the events of %s to find its last verifier verdict: %w; run `mill task show %s`", id, err, id)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		switch evs[i].Kind {
		case "task-verdict":
			var d struct {
				Verdict struct {
					Verdict string `json:"verdict"`
				} `json:"verdict"`
			}
			if err := json.Unmarshal(evs[i].Data, &d); err != nil {
				return false, fmt.Errorf("read the verdict event %d of %s: %w; run `mill task show %s`", evs[i].Seq, id, err, id)
			}
			return d.Verdict.Verdict == "fail", nil
		case "task-status":
			var d store.TaskStatusData
			if err := json.Unmarshal(evs[i].Data, &d); err != nil {
				return false, fmt.Errorf("read the status event %d of %s: %w; run `mill task show %s`", evs[i].Seq, id, err, id)
			}
			if d.Status == store.TaskVerified || d.Status == store.TaskPublished {
				return false, nil
			}
		}
	}
	return false, nil
}

// reverifyLine is what a retry prints for task id, which its verifier rejected and which is
// pending again.
func reverifyLine(id string) string {
	return fmt.Sprintf("Retrying %s: its verifier rejected its last head, so it is back to pending and will be implemented and verified again with the verifier's findings. Next: %s", id, retryNext(id))
}

// retryNext is the command that runs task id once it is pending again.
func retryNext(id string) string {
	if goalID, _ := store.SplitTaskID(id); goalID != "" {
		return "mill run " + goalID
	}
	return "mill task run --file <file> --retry"
}

// retryHeld retries task t, held for a flaky gate, as `mill run --retry-blocked` does
// (reprepareTask), and returns the status it got back. An error says why it did not get it
// back. The caller holds the task's claim.
func retryHeld(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, t store.Task) (string, error) {
	rv, err := newMoveResolver(env, "task retry", paths, cfg, s, env.Stdout)
	if err != nil {
		return "", err
	}
	if err := reprepareTask(ctx, env, s, cfg, paths, rv, t); err != nil {
		if ctx.Err() != nil {
			return "", errors.Join(err, holdInterrupted(context.WithoutCancel(ctx), s, t))
		}
		return "", err
	}
	now, err := s.GetTask(ctx, t.ID)
	if err != nil {
		return "", err
	}
	if now.Status != t.RestackBlockedFrom {
		return "", fmt.Errorf("task %s is %s, not %s as before its gate was flaky; run `mill task show %s`", t.ID, now.Status, t.RestackBlockedFrom, t.ID)
	}
	return now.Status, nil
}

// holdInterrupted holds task t, whose retry was interrupted before its gate passed, as it was
// held before, at the head the retry moved its branch to: the retry gives a task its status back
// before the gate runs.
func holdInterrupted(ctx context.Context, s *store.Store, t store.Task) error {
	now, err := s.GetTask(ctx, t.ID)
	if err != nil {
		return err
	}
	br, err := s.GetBranch(ctx, t.ID)
	if err != nil {
		return err
	}
	restored := now.Status == t.RestackBlockedFrom && br.FlakySHA != "" // a gate that passes clears FlakySHA
	if !restored && !claimwork.RestackBlocked(now) {
		return nil // its gate passed, or it was blocked with its own reason
	}
	return s.HoldAgain(ctx, t.ID, t.RestackBlockedFrom, t.Reason)
}
