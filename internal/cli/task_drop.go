package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
)

const taskDropUsage = `mill task drop <id> -m "<why>"`

// runTaskDrop drops a blocked task, or a pending one that never ran, then removes its
// worktree and local branch. A removal that fails after the task is dropped is reported with
// the command that finishes it.
func runTaskDrop(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "task drop")
	why := fs.String("m", "", "why the task is dropped (required)")
	id, code, ok := goalArg(env, "task drop", taskDropUsage, fs, args)
	if !ok {
		return code
	}
	if strings.TrimSpace(*why) == "" {
		fmt.Fprintln(env.Stderr, "mill task drop: -m is required: say why the task is dropped")
		fmt.Fprintln(env.Stderr, "Usage: "+taskDropUsage)
		return ExitUsage
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill task drop: %v\n", err)
		return ExitError
	}
	paths, _, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()

	release, err := claimTasks(ctx, env, s, "task drop", id)
	if err != nil {
		return fail(err)
	}
	defer release()

	if err := s.DropTask(ctx, id, *why); err != nil {
		return fail(err)
	}
	fmt.Fprintf(env.Stdout, "dropped %s: %s\n", id, *why)

	failed := false
	report := func(what string, err error, finish string) {
		failed = true
		fmt.Fprintf(env.Stderr, "mill task drop: %s is dropped, but %s failed: %v; finish it with `%s`\n", id, what, err, finish)
	}
	br, err := s.GetBranch(ctx, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		fmt.Fprintf(env.Stdout, "%s never ran: no worktree or branch to remove\n", id)
	case err != nil:
		failed = true
		fmt.Fprintf(env.Stderr, "mill task drop: %s is dropped, but reading its branch failed: %v; remove its worktree and branch by hand (`git worktree list`, `git branch -D`)\n", id, err)
	default:
		failed = !removeDroppedCheckout(ctx, env, s, paths.Root, br, report) || failed
	}

	if goalID, _ := store.SplitTaskID(id); goalID != "" {
		printTaskDropNext(ctx, env, s, goalID, id)
	}
	if failed {
		return ExitError
	}
	return ExitOK
}

// removeDroppedCheckout removes the worktree and deletes the local branch of the dropped task
// br belongs to, printing each removal. Failures go to report with the command that finishes
// the step; it returns false when any step failed.
func removeDroppedCheckout(ctx context.Context, env Env, s *store.Store, root string, br store.Branch,
	report func(what string, err error, finish string)) bool {
	id := br.TaskID
	removed := false
	if br.Worktree != "" {
		_, statErr := os.Stat(br.Worktree)
		switch {
		case os.IsNotExist(statErr):
		case statErr != nil:
			report("checking worktree "+br.Worktree, statErr, "git -C "+root+" worktree remove --force "+br.Worktree)
			return false
		default:
			if err := gitx.RemoveWorktree(ctx, root, br.Worktree); err != nil {
				report("removing worktree "+br.Worktree, err, "git -C "+root+" worktree remove --force "+br.Worktree)
				return false
			}
			fmt.Fprintf(env.Stdout, "removed worktree %s\n", br.Worktree)
		}
		removed = true
	}
	if err := gitx.PruneWorktrees(ctx, root); err != nil {
		report("pruning worktrees", err, "git -C "+root+" worktree prune")
		return false
	}
	ok := true
	if br.Name != "" && gitx.BranchExists(ctx, root, br.Name) {
		if err := gitx.DeleteBranch(ctx, root, br.Name); err != nil {
			report("deleting branch "+br.Name, err, "git -C "+root+" branch -D "+br.Name)
			ok = false
		} else {
			fmt.Fprintf(env.Stdout, "deleted branch %s\n", br.Name)
			removed = true
		}
	}
	if removed {
		if err := s.MarkTaskCleaned(ctx, id, map[string]string{"branch": br.Name, "worktree": br.Worktree}); err != nil {
			fmt.Fprintf(env.Stderr, "mill task drop: %s is dropped and its checkout removed, but recording the cleanup failed: %v; the worktree path stays recorded, which is harmless\n", id, err)
			ok = false
		}
	}
	return ok
}

// printTaskDropNext says what happens to the goal after task id was dropped, from the goal's
// status and its tasks.
func printTaskDropNext(ctx context.Context, env Env, s *store.Store, goalID, id string) {
	g, err := s.GetGoal(ctx, goalID)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill task drop: %s is dropped, but reading goal %s failed: %v; see it with `mill goal show %s`\n", id, goalID, err, goalID)
		return
	}
	switch g.Status {
	case store.GoalDropped:
		fmt.Fprintf(env.Stdout, "goal %s is dropped (every task was dropped)\n", goalID)
		return
	case store.GoalDone:
		fmt.Fprintf(env.Stdout, "goal %s is done\n", goalID)
		return
	}
	tasks, err := s.GoalTasks(ctx, goalID)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill task drop: %s is dropped, but reading the tasks of goal %s failed: %v; see them with `mill goal show %s`\n", id, goalID, err, goalID)
		return
	}
	for _, t := range tasks {
		switch t.Status {
		case store.TaskLanded, store.TaskPending, store.TaskRunning, store.TaskVerified, store.TaskPublished, store.TaskCIGreen, store.TaskCIRed, store.TaskMergeable:
			fmt.Fprintf(env.Stdout, "Next: mill sync  (lands goal %s without %s)\n", goalID, id)
			return
		}
	}
	fmt.Fprintf(env.Stdout, "goal %s is %s\n", goalID, g.Status)
}
