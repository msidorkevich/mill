package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/msidorkevich/mill/internal/approvalq"
	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/publish"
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

	claimer := store.NewClaimer("task rebase")
	release, err := claimTasksAs(ctx, env, s, claimer, id)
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
	if err != nil {
		keepPublishBlock(ctx, env, s, t, err)
	}
	if mr.Restacked {
		return rebaseFanIn(ctx, env, s, cfg, paths, claimer, t, mr, err)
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
			keepPublishBlock(ctx, env, s, t, err)
			return fail(err)
		}
		if t.PublishBlocked > 0 {
			fmt.Fprintf(env.Stdout, "%s is already up to date: %s already contains %s (%s).\n", id, mr.Branch, mr.Onto, strx.ShortN(mr.OntoSHA, 10))
			return publishRestored(ctx, env, s, cfg, paths, claimer, "task rebase", t)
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
	if t.PublishBlocked > 0 {
		return publishRestored(ctx, env, s, cfg, paths, claimer, "task rebase", t)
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
func rebaseFanIn(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, claimer store.Claimer, t store.Task, mr taskmove.Result, err error) int {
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
			keepPublishBlock(ctx, env, s, t, err)
			fmt.Fprintf(env.Stderr, "mill task rebase: %v\n", err)
			return ExitError
		}
		if t.PublishBlocked > 0 {
			fmt.Fprintf(env.Stdout, "%s is already up to date: %s already contains its dependencies.\n", id, mr.Branch)
			return publishRestored(ctx, env, s, cfg, paths, claimer, "task rebase", t)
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
	if t.PublishBlocked > 0 {
		return publishRestored(ctx, env, s, cfg, paths, claimer, "task rebase", t)
	}
	if goalID, _ := store.SplitTaskID(id); goalID != "" {
		fmt.Fprintf(env.Stdout, "Next: mill run %s --retry-blocked\n", goalID)
	}
	return ExitOK
}

// keepPublishBlock records moveErr, why moving the publish-blocked task t failed, as the
// reason of its publish block: a failed resolution or gate blocks the task plainly. It does
// nothing for a task that was not publish-blocked.
func keepPublishBlock(ctx context.Context, env Env, s *store.Store, t store.Task, moveErr error) {
	if t.PublishBlocked <= 0 {
		return
	}
	reason := fmt.Sprintf("rebasing it to publish it failed: %v", moveErr)
	var be *taskmove.BlockedError
	if errors.As(moveErr, &be) {
		reason = be.Reason
	}
	if err := s.BlockPublish(context.WithoutCancel(ctx), t.ID, t.PublishBlocked, reason); err != nil {
		fmt.Fprintf(env.Stderr, "mill task rebase: %v\n", err)
	}
}

// publishRestored gives the publish-blocked task t, as it was read before its branch was
// brought up to date, back its verified and approved state and drains the approval queue for
// it: the publish gates a head that no gate has passed. It prints whether the task was
// published, is queued or is blocked again, and returns the exit code of command. The caller
// holds the task's claim as claimer. A conflict with the base branch blocks the task again
// instead of moving it, so that this cannot loop.
func publishRestored(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, claimer store.Claimer, command string, t store.Task) int {
	id := t.ID
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill %s: %v\n", command, err)
		return ExitError
	}
	// Selected first: without a host the task stays publish-blocked.
	h, err := selectGateHost(env, paths, cfg)
	if err != nil {
		return fail(fmt.Errorf("%s cannot be published: %w; fix the host config ([host] in the project config), then run `mill task rebase %s` again", id, err, id))
	}
	now, err := s.GetTask(ctx, id)
	if err != nil {
		return fail(err)
	}
	// A gate that waited for a slot during the move rewrote the status, dropping the mark.
	if now.Status == store.TaskBlocked && now.PublishBlocked == 0 {
		if err := s.BlockPublish(ctx, id, t.PublishBlocked, t.Reason); err != nil {
			return fail(err)
		}
	}
	if err := s.RestorePublishBlocked(ctx, id); err != nil {
		return fail(err)
	}
	so := syncer.Options{Store: s, Cfg: cfg, Paths: paths, Host: h, Out: env.Stdout, Stderr: env.Stderr, Now: env.now,
		Home: env.Home, Claimer: claimer, MaxParallelGates: cfg.MaxParallelGates}
	w := &claimwork.Worker{Store: s, Claimer: claimer, Out: env.Stdout, Cfg: cfg, Paths: paths, Host: h,
		MaxParallelGates: cfg.MaxParallelGates, Who: command, Verb: "rebased",
		LandParent: syncer.LandParent(so), DetectLanding: syncer.DetectLanding(so)}
	// No Move: a second conflict with the base branch blocks the task.
	res, derr := approvalq.Drain(ctx, approvalq.Options{Store: s, Cfg: cfg, Worker: w, TaskIDs: []string{id}, Out: env.Stdout})
	now, err = s.GetTask(context.WithoutCancel(ctx), id)
	if err != nil {
		return fail(errors.Join(derr, err))
	}
	if derr != nil {
		return fail(fmt.Errorf("publishing %s failed: %w; it is %s, run `mill sync` to publish it", id, derr, now.Status))
	}
	// The drain blocks a red gate plainly; here it stays a publish block. A hold for a flaky
	// gate (RestackBlockedFrom) is left as it is.
	if now.Status == store.TaskBlocked && now.PublishBlocked == 0 && now.RestackBlockedFrom == "" {
		if err := s.BlockPublish(ctx, id, t.PublishBlocked, now.Reason); err != nil {
			return fail(err)
		}
	}
	switch {
	case store.IsPublished(now.Status):
		fmt.Fprintf(env.Stdout, "%s is published as %s.\n", id, publish.ReviewRef(id))
	case now.Status == store.TaskLanded:
		fmt.Fprintf(env.Stdout, "%s landed without a pull request: no net change (empty).\n", id)
	case now.Status == store.TaskVerified:
		// Without a waiting entry, only a missing remote leaves an approved task unpublished.
		reason := "publishes when a remote is configured; run `mill sync` then"
		for _, q := range res.Waiting {
			reason = q.Reason
		}
		fmt.Fprintf(env.Stdout, "%s is verified and approved, queued: %s\n", id, reason)
	default:
		return fail(fmt.Errorf("%s is %s: %s", id, now.Status, now.Reason))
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
