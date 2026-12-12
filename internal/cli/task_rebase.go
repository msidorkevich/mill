package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/fanin"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/restack"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/syncer"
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

	var rv *moveResolver
	if !*noResolve {
		if rv, err = newMoveResolver(env, "task rebase", paths, cfg, s, env.Stdout); err != nil {
			return fail(err)
		}
	}
	mr, err := moveTaskOntoBase(ctx, s, cfg, paths, t, rv)
	if mr.Restacked {
		return rebaseFanIn(ctx, env, s, cfg, paths, t, mr, err)
	}
	var ce *moveConflictError
	if errors.As(err, &ce) {
		fmt.Fprintf(env.Stderr, "mill task rebase: rebasing %s onto %s (%s) conflicts; the rebase was aborted and the branch is unchanged.\nConflicting files:\n", id, mr.Onto, strx.ShortN(mr.OntoSHA, 10))
		for _, f := range ce.Files {
			fmt.Fprintf(env.Stderr, "  %s\n", f)
		}
		fmt.Fprintf(env.Stderr, "Run `mill task rebase %s` without --no-resolve to let the resolver try, or edit the task and run it again from scratch.\n", id)
		return ExitError
	}
	var be *moveBlockedError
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
// moveTaskOntoBase, with the messages `mill task rebase` prints for it.
func rebaseFanIn(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, t store.Task, mr moveResult, err error) int {
	id := t.ID
	var ce *moveConflictError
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

// checkBaseNotMoved returns an error when task t, whose branch already contains what it is
// stacked on, has dependencies that have not landed and the base branch has a tip (fetched
// when a remote is configured) that its head does not contain. A task without unlanded
// dependencies passes: moveTaskOntoBase moves it onto the base branch itself.
func checkBaseNotMoved(ctx context.Context, s *store.Store, cfg config.Config, paths project.Paths, t store.Task, mr moveResult) error {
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
	tip, err := currentBaseTip(ctx, cfg, paths.Root)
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

// moveResult describes what moveTaskOntoBase did to a task's branch.
type moveResult struct {
	Onto     string // the branch the task was moved onto (its base or a dependency's branch)
	OntoSHA  string // the commit of Onto the task was moved onto
	Branch   string // the task's branch
	Worktree string // the task's worktree
	OldStart string
	NewStart string
	OldHead  string
	NewHead  string
	// Merged lists the dependencies merged into the new starting point of a fan-in task.
	Merged []string
	// UpToDate is set when the branch already contained its base: nothing changed.
	UpToDate bool
	// Restacked is set for a task with several dependencies (a fan-in restack).
	Restacked bool
	// ConflictFiles and ConflictStep are set when the move conflicted; the branch is unchanged.
	ConflictFiles []string
	ConflictStep  string
	// Resolved is set when the resolver agent resolved a conflict of the move.
	Resolved bool
}

// moveResolver lets moveTaskOntoBase resolve a conflict of a linear move with the resolver
// agent (restack.Move), checked by the publish gate at the new head and the verifier.
type moveResolver struct {
	Pipeline *pipeline.Pipeline
	Out      io.Writer
	Who      string // prefixes the reasons the move blocks the task with
}

// newMoveResolver builds the pipeline the resolver and verifier of a move run in, as run and
// keep build theirs.
func newMoveResolver(env Env, name string, paths project.Paths, cfg config.Config, s *store.Store, out io.Writer) (*moveResolver, error) {
	p, err := newPipeline(env, name, paths, cfg, "", s, out)
	if err != nil {
		return nil, err
	}
	p.MaxParallelGates = cfg.MaxParallelGates
	return &moveResolver{Pipeline: p, Out: out, Who: name}, nil
}

// moveBlockedError reports that a move with the resolver failed: the branch is unchanged and
// the task was blocked with Reason.
type moveBlockedError struct {
	Task   string
	Reason string
}

func (e *moveBlockedError) Error() string { return e.Reason }

// moveConflictError reports that moving a task onto its base conflicted. The move was
// aborted and the branch is unchanged.
type moveConflictError struct {
	Task  string
	Onto  string
	Files []string
	// Step is the fan-in restack step that conflicted; empty for a plain rebase.
	Step string
}

func (e *moveConflictError) Error() string {
	at := ""
	if e.Step != "" {
		at = " at " + e.Step
	}
	return fmt.Sprintf("moving %s onto %s conflicts%s in %s; the move was aborted and the branch is unchanged", e.Task, e.Onto, at, strings.Join(e.Files, ", "))
}

// depNotReadyError reports that a task cannot be moved because a dependency is not
// verified, published or landed yet.
type depNotReadyError struct {
	Task string
	msg  string
}

func (e *depNotReadyError) Error() string { return e.msg }

// moveTaskOntoBase moves task t's own commits onto its current base: the current tip of the
// base branch (fetched when a remote is configured) for a task whose dependencies are all
// landed or that has none, its dependency's branch for one dependency that is not landed, and
// a restack onto its dependencies (fanin.Plan and fanin.Restack) for several. It records the new branch
// state and appends a task-rebased event. A conflict returns a *moveConflictError and leaves
// the branch unchanged; a dependency that is not done returns a *depNotReadyError. The caller
// holds the task's claim and checks its status.
//
// With rv set, a conflict of a linear move is resolved instead (moveResolving): a move that
// fails blocks the task and returns a *moveBlockedError. A fan-in restack never resolves.
func moveTaskOntoBase(ctx context.Context, s *store.Store, cfg config.Config, paths project.Paths, t store.Task, rv *moveResolver) (moveResult, error) {
	id := t.ID
	var mr moveResult
	br, err := s.GetBranch(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return mr, fmt.Errorf("task %s has no branch yet, so there is nothing to rebase; run it first", id)
	}
	if err != nil {
		return mr, err
	}
	mr.Branch, mr.Worktree = br.Name, br.Worktree
	oldStart := br.StartSHA
	if oldStart == "" {
		oldStart = br.BaseSHA
	}
	if oldStart == "" {
		return mr, fmt.Errorf("task %s has no recorded starting point; cannot tell which commits are its own", id)
	}
	mr.OldStart = oldStart

	// Hold the worktree from the checks through the rebase. A worktree that is not a checkout
	// of the branch is left unlocked so that checkMoveWorktree reports it.
	lctx, unlock, err := gitx.LockWorktree(ctx, br.Worktree)
	if err != nil {
		if ctx.Err() != nil || gitx.IsWorktreeOn(ctx, br.Worktree, br.Name) {
			return mr, fmt.Errorf("task %s: %w; wait for the step using it to finish, then rebase again", id, err)
		}
		lctx, unlock = ctx, func() {}
	}
	defer unlock()
	octx := ctx
	ctx = lctx

	deps, err := s.TaskDeps(ctx, id)
	if err != nil {
		return mr, err
	}
	allLanded := true
	var depTasks []store.Task
	for _, d := range deps {
		dt, err := s.GetTask(ctx, d)
		if err != nil {
			return mr, err
		}
		depTasks = append(depTasks, dt)
		allLanded = allLanded && dt.Status == store.TaskLanded
	}
	switch {
	case allLanded:
		// No dependency left that is not on the base branch: move onto its current tip.
		mr.Onto = cfg.BaseBranch
		if mr.OntoSHA, err = currentBaseTip(ctx, cfg, paths.Root); err != nil {
			return mr, err
		}
		// restack.Move records the base branch (Target.Landed): the branch is no longer stacked
		// on a dependency.
	case len(deps) == 1:
		dt := depTasks[0]
		if !store.Done(dt.Status) {
			return mr, &depNotReadyError{Task: id, msg: fmt.Sprintf("dependency %s is %s, not verified, published or landed; run it first", deps[0], dt.Status)}
		}
		db, err := s.GetBranch(ctx, deps[0])
		noRow := errors.Is(err, store.ErrNotFound)
		if err != nil && !noRow {
			return mr, fmt.Errorf("dependency %s is %s but reading its branch failed: %w", deps[0], dt.Status, err)
		}
		if noRow {
			return mr, fmt.Errorf("dependency %s is %s but has no branch: %w", deps[0], dt.Status, err)
		}
		mr.Onto = db.Name
		if mr.OntoSHA, err = gitx.RevParse(ctx, paths.Root, db.Name); err != nil {
			return mr, fmt.Errorf("dependency branch %q: %w", db.Name, err)
		}
	default:
		mr.Restacked = true
		return restackTask(ctx, s, cfg, paths, t, br, mr)
	}

	if err := checkMoveWorktree(ctx, br); err != nil {
		return mr, err
	}
	head, err := gitx.RevParse(ctx, br.Worktree, "HEAD")
	if err != nil {
		return mr, err
	}
	mr.OldHead = head
	upToDate, err := gitx.IsAncestor(ctx, br.Worktree, mr.OntoSHA, head)
	if err != nil {
		return mr, err
	}
	if upToDate {
		mr.UpToDate, mr.NewStart, mr.NewHead = true, oldStart, head
		return mr, nil
	}
	if rv != nil {
		// restack.Move holds the worktree itself, and runs the gate and the verifier without it.
		unlock()
		return moveResolving(octx, s, cfg, paths, rv, t, br, mr, allLanded)
	}

	if head != br.HeadSHA {
		return mr, fmt.Errorf("branch %s is at %s but mill recorded head %s; reset it to the recorded head before rebasing", br.Name, strx.ShortN(head, 10), strx.ShortN(br.HeadSHA, 10))
	}
	// restack.Move holds the worktree itself.
	unlock()
	o := restack.Options{
		Store: s, Cfg: cfg, ReturnConflict: true,
		Claims: &claimwork.Worker{Store: s, Cfg: cfg, Paths: paths, MaxParallelGates: cfg.MaxParallelGates,
			Who: "task rebase", Verb: "rebased"},
	}
	res, err := restack.Move(octx, o, t, br, restack.Target{Onto: mr.Onto, OntoSHA: mr.OntoSHA, Landed: allLanded})
	if err != nil {
		return mr, err
	}
	if len(res.Conflict) > 0 {
		mr.ConflictFiles = res.Conflict
		return mr, &moveConflictError{Task: id, Onto: mr.Onto, Files: res.Conflict}
	}
	if res.Conflict != nil {
		// A step failed without conflicting files (an index.lock, the squash, starting the
		// rebase): the reason says which. The task is not blocked, so drop the advice for one.
		reason := strings.TrimSuffix(res.Reason, "; run `mill keep` or `mill run --retry-blocked` to try again")
		return mr, fmt.Errorf("%s; the task is not blocked: fix the problem and run `mill task rebase %s` again", reason, id)
	}
	if res.Blocked {
		// Only a failed preflight blocks a move that returns its conflicts.
		return mr, &moveBlockedError{Task: id, Reason: res.Reason}
	}
	if res.UpToDate {
		mr.UpToDate, mr.NewStart, mr.NewHead = true, oldStart, head
		return mr, nil
	}
	mr.NewStart, mr.NewHead = res.New.StartSHA, res.New.HeadSHA
	goalID, _ := store.SplitTaskID(id)
	if _, err := s.AppendEvent(ctx, "task-rebased", goalID, id, map[string]any{"old_start": oldStart, "new_start": mr.NewStart}); err != nil {
		return mr, err
	}
	return mr, nil
}

// moveResolving moves task t's branch br onto mr.OntoSHA with restack.Move: a conflict runs the
// resolver once, and a resolution must pass the publish gate at the new head and the verifier.
// It records the branch as a plain rebase does and appends a task-rebased event. A failed move
// leaves the branch unchanged, blocks the task and returns a *moveBlockedError; a task that was
// not blocked by a restack is blocked plainly, so that sync never restores it.
func moveResolving(ctx context.Context, s *store.Store, cfg config.Config, paths project.Paths, rv *moveResolver, t store.Task, br store.Branch, mr moveResult, landed bool) (moveResult, error) {
	id := t.ID
	restackBlocked := claimwork.RestackBlocked(t)
	mt := t
	if !restackBlocked {
		// restack.Move blocks a failed move as a restack block, recording the task's status,
		// which must be verified or published; the plain block below replaces it.
		mt.Status = store.TaskVerified
	}
	o := restack.Options{
		Pipeline: rv.Pipeline, Store: s, Cfg: cfg, Origin: store.OriginResolve, Verify: true,
		Claims: &claimwork.Worker{Store: s, Out: rv.Out, Cfg: cfg, Paths: paths, Host: rv.Pipeline.Host,
			MaxParallelGates: cfg.MaxParallelGates, Who: rv.Who, Verb: "rebased"},
		Gate: func(ctx context.Context, t store.Task, br store.Branch) (gate.Result, error) {
			po := publish.Options{Store: s, Cfg: cfg, Paths: paths, Host: rv.Pipeline.Host, TaskID: t.ID, Out: rv.Out,
				MaxParallelGates: cfg.MaxParallelGates}
			return publish.GateAtHead(ctx, po, t, br, "rebase")
		},
	}
	res, err := restack.Move(ctx, o, mt, br, restack.Target{Onto: mr.Onto, OntoSHA: mr.OntoSHA, Landed: landed})
	if err != nil {
		return mr, err
	}
	if res.Blocked {
		if !restackBlocked {
			now, err := s.GetTask(ctx, id)
			if err != nil {
				return mr, err
			}
			if now.RestackBlockedFrom != "" {
				if err := s.SetTaskStatus(ctx, id, store.TaskBlocked, "", res.Reason); err != nil {
					return mr, fmt.Errorf("block %s (%s): %w", id, res.Reason, err)
				}
			}
		}
		return mr, &moveBlockedError{Task: id, Reason: res.Reason}
	}
	if res.UpToDate {
		mr.UpToDate, mr.NewStart, mr.NewHead = true, mr.OldStart, mr.OldHead
		return mr, nil
	}
	mr.NewStart, mr.NewHead, mr.Resolved = res.New.StartSHA, res.New.HeadSHA, res.Agent
	goalID, _ := store.SplitTaskID(id)
	if _, err := s.AppendEvent(ctx, "task-rebased", goalID, id, map[string]any{"old_start": mr.OldStart, "new_start": mr.NewStart}); err != nil {
		return mr, err
	}
	return mr, nil
}

// currentBaseTip fetches the remote, when one is configured in git, and returns the tip of
// the base branch that holds landed work (see landedBaseTip).
func currentBaseTip(ctx context.Context, cfg config.Config, root string) (string, error) {
	if cfg.Remote != "" {
		if _, err := gitx.RemoteURL(ctx, root, cfg.Remote); err == nil {
			if err := gitx.Fetch(ctx, root, cfg.Remote); err != nil {
				return "", fmt.Errorf("fetch %s: %w; check that remote %q is reachable, then rebase again", cfg.Remote, err, cfg.Remote)
			}
		}
	}
	return landedBaseTip(ctx, cfg, root)
}

// landedBaseTip returns the commit of the base branch that holds landed work: the remote
// tracking ref, or the local base branch when no remote is configured (as fanin does).
func landedBaseTip(ctx context.Context, cfg config.Config, root string) (string, error) {
	ref := "refs/heads/" + cfg.BaseBranch
	if cfg.Remote != "" {
		if _, err := gitx.RemoteURL(ctx, root, cfg.Remote); err == nil {
			ref = "refs/remotes/" + cfg.Remote + "/" + cfg.BaseBranch
		}
	}
	tip, err := gitx.RevParse(ctx, root, ref)
	if err != nil {
		return "", fmt.Errorf("base branch %q: resolve %s: %w; fetch or restore it, then rebase again", cfg.BaseBranch, ref, err)
	}
	return tip, nil
}

// restackTask moves a task with several dependencies: it resets the branch to its deepest
// dependency (or the remote base branch when that one landed), merges the other dependencies
// that have not landed and replays the task's own commits. A conflict aborts and leaves the
// branch unchanged.
func restackTask(ctx context.Context, s *store.Store, cfg config.Config, paths project.Paths, t store.Task, br store.Branch, mr moveResult) (moveResult, error) {
	id := t.ID
	root := paths.Root
	tg, err := fanin.Plan(ctx, s, cfg, root, t)
	if err != nil {
		return mr, err
	}
	if tg.Wait != "" {
		return mr, &depNotReadyError{Task: id, msg: fmt.Sprintf("task %s cannot be rebased yet: %s; run it first", id, tg.Wait)}
	}
	// Like a task with one dependency, use the dependencies' branches as they are in git.
	for i, p := range tg.Parents {
		if p.Landed {
			continue
		}
		tip, err := gitx.RevParse(ctx, root, p.Branch)
		if err != nil {
			return mr, fmt.Errorf("dependency branch %q: %w", p.Branch, err)
		}
		tg.Parents[i].Head = tip
		if i == 0 {
			tg.BaseSHA = tip
		}
	}
	mr.Onto, mr.OntoSHA = tg.Onto, tg.BaseSHA

	if err := checkMoveWorktree(ctx, br); err != nil {
		return mr, err
	}
	head, err := gitx.RevParse(ctx, br.Worktree, "HEAD")
	if err != nil {
		return mr, err
	}
	if head != br.HeadSHA {
		return mr, fmt.Errorf("branch %s is at %s but mill recorded head %s; reset it to the recorded head before rebasing", br.Name, strx.ShortN(head, 10), strx.ShortN(br.HeadSHA, 10))
	}
	mr.OldHead = head
	moved, err := tg.Moved(ctx, root, br)
	if err != nil {
		return mr, err
	}
	if !moved {
		mr.UpToDate, mr.NewStart, mr.NewHead = true, mr.OldStart, head
		return mr, nil
	}

	fr, err := fanin.Restack(ctx, fanin.Options{Branch: br, Target: tg})
	var ce *fanin.ConflictError
	if errors.As(err, &ce) {
		mr.ConflictFiles, mr.ConflictStep = ce.Files, ce.Step
		return mr, &moveConflictError{Task: id, Onto: tg.Onto, Files: ce.Files, Step: ce.Step}
	}
	if err != nil {
		return mr, err
	}

	br.Base, br.BaseSHA, br.StartSHA, br.HeadSHA = tg.Base, tg.BaseSHA, fr.StartSHA, fr.Head
	if err := s.SaveBranch(ctx, br); err != nil {
		return mr, fmt.Errorf("the branch was restacked to %s but recording it failed: %w; run `git reset --hard %s` in %s, or record the new head", strx.ShortN(fr.Head, 10), err, head, br.Worktree)
	}
	mr.NewStart, mr.NewHead, mr.Merged = fr.StartSHA, fr.Head, fr.Merged
	goalID, _ := store.SplitTaskID(id)
	if _, err := s.AppendEvent(ctx, "task-rebased", goalID, id, map[string]any{"old_start": mr.OldStart, "new_start": fr.StartSHA, "onto": tg.Onto, "merged": fr.Merged}); err != nil {
		return mr, err
	}
	return mr, nil
}

// checkMoveWorktree refuses to move a branch whose worktree is not on it or has uncommitted
// changes.
func checkMoveWorktree(ctx context.Context, br store.Branch) error {
	if !gitx.IsWorktreeOn(ctx, br.Worktree, br.Name) {
		return fmt.Errorf("worktree %s is not a checkout of %s; restore it before rebasing", br.Worktree, br.Name)
	}
	dirty, err := gitx.HasChanges(ctx, br.Worktree)
	if err != nil {
		return err
	}
	if dirty {
		return fmt.Errorf("worktree %s has uncommitted changes; commit or discard them, then rebase again", br.Worktree)
	}
	return nil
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
