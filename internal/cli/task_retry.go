package cli

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/store"
)

const taskRetryUsage = "mill task retry <id>"

// runTaskRetry puts one blocked or failed task back to pending, leaving every other task of
// its goal as it is. A rejected task, or one held by a rejected dependency, is refused with
// the `mill review reopen` that releases it.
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
	_, _, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	release, err := claimTasks(ctx, env, s, "task retry", id)
	if err != nil {
		return fail(err)
	}
	defer release()
	t, err := s.GetTask(ctx, id)
	if err != nil {
		return fail(err)
	}
	switch {
	case t.HeldBy == id:
		return fail(fmt.Errorf("task %s was rejected (%s): run `mill review reopen %s` to put it back to pending and release the tasks it holds; nothing was changed", id, t.Reason, id))
	case t.HeldBy != "":
		return fail(fmt.Errorf("task %s is on hold because its dependency %s was rejected: run `mill review reopen %s` to release it; nothing was changed", id, t.HeldBy, t.HeldBy))
	case t.Status != store.TaskBlocked && t.Status != store.TaskFailed:
		return fail(fmt.Errorf("task %s is %s: only a blocked or failed task is retried; nothing was changed", id, t.Status))
	}
	recordTaskOps(ctx, env, s, "task retry", store.OpRetry, id, "")
	if err := s.RetryTask(ctx, id); err != nil {
		return fail(err)
	}
	next := "mill task run --file <file> --retry"
	if goalID, _ := store.SplitTaskID(id); goalID != "" {
		next = "mill run " + goalID
	}
	fmt.Fprintf(env.Stdout, "Retrying %s: back to pending. Next: %s\n", id, next)
	return ExitOK
}
