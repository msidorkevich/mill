package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/syncer"
	"github.com/msidorkevich/mill/internal/taskmove"
)

func runTaskRebase(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "task rebase")
	noResolve := fs.Bool("no-resolve", false, "abort on a conflict and list the conflicting files instead of running the resolver")
	id, code, ok := goalArg(env, "task rebase", "mill task rebase [--no-resolve] <id>", fs, args)
	if !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill task rebase: %v\n", err)
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()

	release, err := claimTasks(ctx, env, s, "task rebase", id)
	if err != nil {
		return fail(err)
	}
	defer release()

	t, err := s.GetTask(ctx, id)
	if err != nil {
		return fail(err)
	}
	switch t.Status {
	case store.TaskPending, store.TaskBlocked, store.TaskFailed:
	default:
		return fail(fmt.Errorf("task %s is %s: only a pending, blocked or failed task can be rebased", id, t.Status))
	}
	recordTaskOps(ctx, env, s, "task rebase", store.OpRebase, id, "")

	var rv *taskmove.Resolver
	if !*noResolve {
		if rv, err = newMoveResolver(env, "task rebase", paths, cfg, s, env.Stdout); err != nil {
			return fail(err)
		}
	}
	mr, err := taskmove.Move(ctx, s, cfg, paths, t, rv)
	if mr.Restacked {
		return rebaseFanIn(ctx, env, s, cfg, paths, t, mr, err)
	}
	var ce *taskmove.ConflictError
	if errors.As(err, &ce) {
		fmt.Fprintf(env.Stderr, "mill task rebase: rebasing %s onto %s (%s) conflicts; the rebase was aborted and the branch is unchanged.\nConflicting files:\n", id, mr.Onto, strx.ShortN(mr.OntoSHA, 10))
		for _, f := range ce.Files {
			fmt.Fprintf(env.Stderr, "  %s\n", f)
		}
		fmt.Fprintf(env.Stderr, "Run `mill task rebase %s` without --no-resolve to let the resolver try, or edit the task and run it again from scratch.\n", id)
		return ExitError
	}
	var be *taskmove.BlockedError
	if errors.As(err, &be) {
		fmt.Fprintf(env.Stderr, "mill task rebase: %s is blocked: %s\n", id, be.Reason)
		return ExitError
	}
	if err != nil {
		return fail(err)
	}
	if mr.UpToDate {
		if err := checkBaseNotMoved(ctx, s, cfg, paths, t, mr); err != nil {
			return fail(err)
		}
		fmt.Fprintf(env.Stdout, "%s is already up to date: %s already contains %s (%s). Nothing changed.\n", id, mr.Branch, mr.Onto, strx.ShortN(mr.OntoSHA, 10))
		if t.RestackBlockedFrom != "" {
			return restoreAfterRebase(ctx, env, s, cfg, paths, t, mr.Onto)
		}
		return ExitOK
	}

	fmt.Fprintf(env.Stdout, "Rebased %s onto %s.\n  starting point  %s -> %s\n  head            %s -> %s\n", id, mr.Onto, strx.ShortN(mr.OldStart, 10), strx.ShortN(mr.NewStart, 10), strx.ShortN(mr.OldHead, 10), strx.ShortN(mr.NewHead, 10))
	if mr.Resolved {
		fmt.Fprintln(env.Stdout, "The resolver resolved the conflicts; the gate and the verifier passed.")
	}
	if t.RestackBlockedFrom != "" {
		return restoreAfterRebase(ctx, env, s, cfg, paths, t, mr.Onto)
	}
	goalID, _ := store.SplitTaskID(id)
	if goalID != "" {
		fmt.Fprintf(env.Stdout, "Next: mill run %s --retry-blocked\n", goalID)
	} else {
		fmt.Fprintln(env.Stdout, "Next: mill task run --file <file> --retry")
	}
	return ExitOK
}

// rebaseFanIn reports the outcome of restacking a task with several dependencies, done by
// taskmove.Move, with the messages `mill task rebase` prints for it.
func rebaseFanIn(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, t store.Task, mr taskmove.Result, err error) int {
	id := t.ID
	var ce *taskmove.ConflictError
	if errors.As(err, &ce) {
		fmt.Fprintf(env.Stderr, "mill task rebase: restacking %s onto %s (%s) conflicts at %s; the restack was aborted and the branch is unchanged.\nConflicting files:\n", id, mr.Onto, strx.ShortN(mr.OntoSHA, 10), ce.Step)
		for _, f := range ce.Files {
			fmt.Fprintf(env.Stderr, "  %s\n", f)
		}
		fmt.Fprintln(env.Stderr, "Edit the task and run it again from scratch.")
		return ExitError
	}
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill task rebase: %v\n", err)
		return ExitError
	}
	if mr.UpToDate {
		if err := checkBaseNotMoved(ctx, s, cfg, paths, t, mr); err != nil {
			fmt.Fprintf(env.Stderr, "mill task rebase: %v\n", err)
			return ExitError
		}
		fmt.Fprintf(env.Stdout, "%s is already up to date: %s already contains its dependencies. Nothing changed.\n", id, mr.Branch)
		if t.RestackBlockedFrom != "" {
			return restoreAfterRebase(ctx, env, s, cfg, paths, t, mr.Onto)
		}
		return ExitOK
	}

	merged := "none"
	if len(mr.Merged) > 0 {
		merged = strings.Join(mr.Merged, ", ")
	}
	fmt.Fprintf(env.Stdout, "Restacked %s onto %s and merged %s.\n  starting point  %s -> %s\n  head            %s -> %s\n",
		id, mr.Onto, merged, strx.ShortN(mr.OldStart, 10), strx.ShortN(mr.NewStart, 10), strx.ShortN(mr.OldHead, 10), strx.ShortN(mr.NewHead, 10))
	if t.RestackBlockedFrom != "" {
		return restoreAfterRebase(ctx, env, s, cfg, paths, t, mr.Onto)
	}
	if goalID, _ := store.SplitTaskID(id); goalID != "" {
		fmt.Fprintf(env.Stdout, "Next: mill run %s --retry-blocked\n", goalID)
	}
	return ExitOK
}

// newMoveResolver builds the pipeline the resolver and verifier of a move run in, as run and
// keep build theirs.
func newMoveResolver(env Env, name string, paths project.Paths, cfg config.Config, s *store.Store, out io.Writer) (*taskmove.Resolver, error) {
	p, err := newPipeline(env, name, paths, cfg, "", s, out)
	if err != nil {
		return nil, err
	}
	p.MaxParallelGates = cfg.MaxParallelGates
	return &taskmove.Resolver{Pipeline: p, Out: out, Who: name}, nil
}

// checkBaseNotMoved returns an error when task t, whose branch already contains what it is
// stacked on, has dependencies that have not landed and the base branch has a tip (fetched
// when a remote is configured) that its head does not contain. A task without unlanded
// dependencies passes: taskmove.Move moves it onto the base branch itself.
func checkBaseNotMoved(ctx context.Context, s *store.Store, cfg config.Config, paths project.Paths, t store.Task, mr taskmove.Result) error {
	deps, err := s.TaskDeps(ctx, t.ID)
	if err != nil {
		return err
	}
	var unlanded []string
	for _, d := range deps {
		dt, err := s.GetTask(ctx, d)
		if err != nil {
			return err
		}
		if dt.Status != store.TaskLanded {
			unlanded = append(unlanded, d)
		}
	}
	if len(unlanded) == 0 {
		return nil
	}
	tip, err := taskmove.CurrentBaseTip(ctx, cfg, paths.Root)
	if err != nil {
		return err
	}
	contained, err := gitx.IsAncestor(ctx, paths.Root, tip, mr.NewHead)
	if err != nil {
		return err
	}
	if contained {
		return nil
	}
	goalID, _ := store.SplitTaskID(t.ID)
	return fmt.Errorf("%s contains its dependencies, but %s moved to %s and its unlanded dependencies %s are not on it yet; run `mill run %s --retry-blocked` to restack them onto %s and retry",
		t.ID, cfg.BaseBranch, strx.ShortN(tip, 10), strings.Join(unlanded, ", "), goalID, cfg.BaseBranch)
}

// restoreAfterRebase gives task t, blocked by a restack conflict and now rebased onto onto,
// back the status it had (verified or published), as a sync does after a restack: the gate
// re-runs and a published task is re-published. The caller holds the task's claim.
func restoreAfterRebase(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, t store.Task, onto string) int {
	status, err := restoreRestackBlocked(ctx, env, s, cfg, paths, t, onto)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill task rebase: %v\n", err)
		return ExitError
	}
	fmt.Fprintf(env.Stdout, "%s is %s again; it was blocked only because a restack conflicted.\n", t.ID, status)
	return ExitOK
}

// restoreRestackBlocked is restoreAfterRebase without the output: it returns the task's
// status after the restore, or an error saying what failed and what to do next.
func restoreRestackBlocked(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, t store.Task, onto string) (string, error) {
	h, err := selectGateHost(env, paths, cfg)
	if err != nil {
		return "", fmt.Errorf("%s was rebased but its status %s could not be restored: %v; fix the host config ([host] in the project config), then run `mill task rebase %s` again", t.ID, t.RestackBlockedFrom, err, t.ID)
	}
	res, err := syncer.Restore(ctx, syncer.Options{Store: s, Cfg: cfg, Paths: paths, Host: h, Out: env.Stdout, Home: env.Home}, t.ID, onto)
	if err != nil {
		return "", fmt.Errorf("%s was rebased but restoring its status %s failed: %v; run `mill task rebase %s` again", t.ID, t.RestackBlockedFrom, err, t.ID)
	}
	if len(res.Blocked) > 0 {
		return "", fmt.Errorf("%s was rebased but is blocked again: %s", t.ID, res.Blocked[0].Reason)
	}
	now, err := s.GetTask(ctx, t.ID)
	if err != nil {
		return "", err
	}
	return now.Status, nil
}
