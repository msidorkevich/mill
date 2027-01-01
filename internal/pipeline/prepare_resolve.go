package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/fanin"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// stoppedError is returned by prepare when an agent run during preparation had to stop
// (budget, rate limit, interruption, timeout); the run loop blocks the task with the stop.
type stoppedError struct {
	stop        string
	rateLimited bool
	resetsAt    time.Time
	limitRunner string
	unreachable bool
	budgetRef   string // the task or goal whose budget caused the stop, when a budget did
}

func (e *stoppedError) Error() string { return e.stop }

// mergeDependency merges dependency m into the new worktree wt of branch name. Conflicts that
// rerere does not resolve go to the resolver agent. It returns nil when the merge is committed.
// Otherwise it aborts the merge and removes the worktree and branch, and returns a
// *blockedError (the conflict could not be resolved), a *stoppedError (the resolver had to
// stop) or mill's own error joined with any cleanup error.
func (p *Pipeline) mergeDependency(ctx context.Context, t store.Task, wt, name string, m mergeDep) error {
	// Hold the worktree from the merge through the resolver, the commit or the abort.
	lctx, unlock, err := gitx.LockWorktree(ctx, wt)
	if err != nil {
		return errors.Join(fmt.Errorf("merge dependency %s: %w", m.id, err), p.abortCreated(ctx, wt, name))
	}
	defer unlock()
	ctx = lctx
	ms, err := gitx.MergeStart(ctx, wt, m.rev, m.message, true)
	if err != nil {
		return errors.Join(fmt.Errorf("merge dependency %s: %w", m.id, err), p.abortCreated(ctx, wt, name))
	}
	if ms.Done {
		if ms.RerereResolved {
			p.logf("%s: rerere resolved the conflict with dependency %s", t.ID, m.id)
		}
		return nil
	}
	files := ms.Files
	conflict := fmt.Sprintf("dependency %s (branch %s) conflicts with the other dependencies in %s; resolve the conflict in the plan or by hand",
		m.id, m.branch, strings.Join(files, ", "))
	in, err := p.prepareResolverInput(ctx, t, wt, m, files)
	if err != nil {
		return errors.Join(fmt.Errorf("%s: %w", conflict, err), p.abortCreated(ctx, wt, name))
	}
	p.logf("%s: dependency %s conflicts in %s; starting the resolver", t.ID, m.id, strings.Join(files, ", "))
	out, err := p.Resolve(ctx, t.ID, in, wt)
	if err != nil {
		return errors.Join(fmt.Errorf("resolve the conflict with dependency %s: %w", m.id, err), p.abortCreated(ctx, wt, name))
	}
	if out.Stop != "" {
		if cerr := p.abortCreated(ctx, wt, name); cerr != nil {
			return fmt.Errorf("the resolver stopped (%s): %w", out.Stop, cerr)
		}
		return &stoppedError{stop: out.Stop, rateLimited: out.RateLimited, resetsAt: out.ResetsAt, limitRunner: out.LimitRunner,
			unreachable: out.Status == string(runner.StatusUnreachable), budgetRef: out.BudgetRef}
	}
	failed := out.Reason
	if failed == "" {
		marked, err := gitx.HasConflictMarkers(ctx, wt, files)
		if err != nil {
			return errors.Join(fmt.Errorf("%s: %w", conflict, err), p.abortCreated(ctx, wt, name))
		}
		if len(marked) > 0 {
			failed = fmt.Sprintf("conflict markers remain in %s (the resolver said: %s)", strings.Join(marked, ", "), strx.OneLineMax(out.Output.Summary, 160))
		} else if _, err := gitx.MergeContinue(ctx, wt, files, m.message); err != nil {
			failed = fmt.Sprintf("committing the merge failed: %v (the resolver said: %s)", err, strx.OneLineMax(out.Output.Summary, 160))
		}
	}
	if failed != "" {
		reason := conflict + "; the resolver failed: " + failed
		if cerr := p.abortCreated(ctx, wt, name); cerr != nil {
			return fmt.Errorf("%s: %w", reason, cerr)
		}
		return &blockedError{reason}
	}
	p.logf("%s: resolver resolved the conflict with dependency %s in %s", t.ID, m.id, strings.Join(files, ", "))
	return nil
}

// prepareResolverInput builds the resolver's input for a stopped merge of m into wt: the
// conflicted files' hunks and the commits on both sides since their merge base.
func (p *Pipeline) prepareResolverInput(ctx context.Context, t store.Task, wt string, m mergeDep, files []string) (prompt.ResolverInput, error) {
	in := prompt.ResolverInput{Task: t.Spec, Merging: fmt.Sprintf("%s (branch %s)", m.id, m.branch),
		NarrowCheck: p.Cfg.NarrowCheck, VerifyHint: p.Cfg.VerifyHint}
	for _, f := range files {
		h, err := gitx.ConflictHunks(ctx, wt, f)
		if err != nil {
			return in, fmt.Errorf("read the conflict in %s: %w", f, err)
		}
		in.Conflicts = append(in.Conflicts, prompt.ConflictFile{Path: f, Hunks: h})
	}
	base, err := gitx.Run(ctx, wt, "merge-base", "HEAD", m.rev)
	if err != nil {
		return in, fmt.Errorf("find the merge base of HEAD and %s: %w", m.branch, err)
	}
	if in.BaseCommits, err = commitsBetween(ctx, wt, base, "HEAD"); err != nil {
		return in, err
	}
	if in.OtherCommits, err = commitsBetween(ctx, wt, base, m.rev); err != nil {
		return in, err
	}
	return in, nil
}

// commitsBetween summarises the commits in from..to for the resolver's prompt.
func commitsBetween(ctx context.Context, dir, from, to string) ([]prompt.BaseCommit, error) {
	sums, err := gitx.CommitSummaries(ctx, dir, from, to)
	if err != nil {
		return nil, err
	}
	var out []prompt.BaseCommit
	for _, c := range sums {
		out = append(out, prompt.BaseCommit{SHA: c.SHA, Subject: c.Subject, Trailers: strings.Join(c.Trailers, "\n")})
	}
	return out, nil
}

// abortCreated aborts the merge in progress in wt, if any, and removes the worktree and branch
// this preparation created. The abort failing matters only when the removal fails too, since
// removing the worktree also drops its merge state.
func (p *Pipeline) abortCreated(ctx context.Context, wt, name string) error {
	ctx = context.WithoutCancel(ctx)
	var abortErr error
	if _, err := gitx.Run(ctx, wt, "rev-parse", "-q", "--verify", "MERGE_HEAD"); err == nil {
		abortErr = gitx.MergeAbort(ctx, wt)
	}
	if err := p.removeCreated(ctx, wt, name); err != nil {
		return errors.Join(abortErr, err)
	}
	return nil
}

// followParentHead moves the own commits (StartSHA..head) of task t's existing branch br onto
// its dependency's current head, or the base tip when every dependency landed, when the branch
// no longer holds that point: a parent was redone, fixed, restacked or landed since the branch
// was made. It records the new base, StartSHA and head, so a dependent prepared later starts on
// the moved head. A task without dependencies keeps its original base. A conflict runs the
// resolver; one it cannot resolve leaves the branch unchanged and returns a *blockedError, a
// resolver that had to stop a *stoppedError.
func (p *Pipeline) followParentHead(ctx context.Context, t store.Task, br store.Branch) (store.Branch, error) {
	// A run of Follow, or of a task just stacked on a sibling, starts where its caller moved
	// the branch (or, after a failed move, with that failure's findings).
	if _, following := followFrom(ctx); following {
		return br, nil
	}
	if stacked, err := p.stackPending(ctx, t.ID); err != nil || stacked {
		return br, err
	}
	deps, err := p.Store.TaskDeps(ctx, t.ID)
	if err != nil {
		return br, fmt.Errorf("read the dependencies of %s to move it onto their current head: %w", t.ID, err)
	}
	if len(deps) == 0 {
		return br, nil
	}
	tg, err := fanin.Start(ctx, p.Store, p.Cfg, p.Paths.Root, t)
	if err != nil {
		return br, fmt.Errorf("work out the current head of the dependencies of %s: %w", t.ID, err)
	}
	if tg.Wait != "" {
		return br, &blockedError{tg.Wait}
	}
	if tg.Warning != "" {
		p.logf("%s: warning: %s", t.ID, tg.Warning)
	}
	moved, err := tg.Moved(ctx, p.Paths.Root, br)
	if err != nil {
		return br, fmt.Errorf("check whether %s holds the current head of its dependencies: %w", t.ID, err)
	}
	if !moved {
		return br, nil
	}
	oldStart := branchStart(br)
	if br, err = p.moveOnto(ctx, t, br, tg); err != nil {
		var ce *fanin.ConflictError
		if errors.As(err, &ce) {
			return br, &blockedError{err.Error() + "; resolve the conflict by hand or retry the task"}
		}
		return br, err
	}
	p.logMoved(t, oldStart, tg)
	return br, nil
}

// moveOnto moves the own commits of task t's branch br onto tg with fanin.Restack, running the
// resolver on a conflict, and returns br with the new base, StartSHA and head; it records
// nothing. On a failure it returns br unchanged with a *stoppedError when the resolver had to
// stop, an error wrapping the *fanin.ConflictError when a conflict was not resolved, and any
// other failure as it is.
func (p *Pipeline) moveOnto(ctx context.Context, t store.Task, br store.Branch, tg fanin.Target) (store.Branch, error) {
	res, err := fanin.Restack(ctx, fanin.Options{Branch: br, Target: tg, Resolve: p.prepareFollowResolver(t, br)})
	if err != nil {
		var se *stoppedError
		if errors.As(err, &se) {
			return br, se
		}
		var ce *fanin.ConflictError
		if errors.As(err, &ce) {
			return br, fmt.Errorf("moving %s onto %s (%s) conflicts: %w", t.ID, tg.Onto, strx.ShortN(tg.BaseSHA, 10), err)
		}
		return br, fmt.Errorf("move %s onto %s (%s): %w", t.ID, tg.Onto, strx.ShortN(tg.BaseSHA, 10), err)
	}
	br.Base, br.BaseSHA, br.StartSHA, br.HeadSHA = tg.Base, tg.BaseSHA, res.StartSHA, res.Head
	return br, nil
}

// logMoved logs that moveOnto moved task t from oldStart onto tg.
func (p *Pipeline) logMoved(t store.Task, oldStart string, tg fanin.Target) {
	p.logf("%s: moved its own commits from %s onto %s (%s)", t.ID, strx.ShortN(oldStart, 10), tg.Onto, strx.ShortN(tg.BaseSHA, 10))
}

// prepareFollowResolver runs the resolver agent on a stop of moveOnto's move. A resolver
// that had to stop returns a *stoppedError; one that failed or left conflict markers
// an error that fails the move.
func (p *Pipeline) prepareFollowResolver(t store.Task, br store.Branch) fanin.Resolver {
	return func(ctx context.Context, stop fanin.Stop) error {
		in := prompt.ResolverInput{Task: t.Spec, Merging: fmt.Sprintf("%s (%s)", stop.Onto, stop.Step),
			NarrowCheck: p.Cfg.NarrowCheck, VerifyHint: p.Cfg.VerifyHint}
		for _, f := range stop.Files {
			h, err := gitx.ConflictHunks(ctx, br.Worktree, f)
			if err != nil {
				return fmt.Errorf("read the conflict in %s: %w", f, err)
			}
			in.Conflicts = append(in.Conflicts, prompt.ConflictFile{Path: f, Hunks: h})
		}
		p.logf("%s: %s conflicts in %s; starting the resolver", t.ID, stop.Step, strings.Join(stop.Files, ", "))
		out, err := p.Resolve(ctx, t.ID, in, br.Worktree)
		if err != nil {
			return err
		}
		if out.Stop != "" {
			return &stoppedError{stop: out.Stop, rateLimited: out.RateLimited, resetsAt: out.ResetsAt, limitRunner: out.LimitRunner,
				unreachable: out.Status == string(runner.StatusUnreachable), budgetRef: out.BudgetRef}
		}
		if out.Reason != "" {
			return fmt.Errorf("the resolver failed: %s", out.Reason)
		}
		marked, err := gitx.HasConflictMarkers(ctx, br.Worktree, stop.Files)
		if err != nil {
			return err
		}
		if len(marked) > 0 {
			return fmt.Errorf("conflict markers remain in %s (the resolver said: %s)", strings.Join(marked, ", "), strx.OneLineMax(out.Output.Summary, 160))
		}
		return nil
	}
}
