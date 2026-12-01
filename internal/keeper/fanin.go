package keeper

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/fanin"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
)

// restackFanIn keeps a task with several dependencies on top of them. When a parent moved or
// landed (fanin.Target.Moved), the task is restacked if a parent landed or a parent's tip
// conflicts with its head; otherwise it is left alone. The restack resets the branch to the
// deepest parent (or the remote base branch when that parent landed), merges the other parents
// that have not landed and replays the task's own commits. Conflicts go to rerere, then the
// resolver agent; any failure puts the branch back and blocks the task.
func (k *keeper) restackFanIn(ctx context.Context, t store.Task, br store.Branch) error {
	root := k.Paths.Root
	tg, err := fanin.Plan(ctx, k.Store, k.Cfg, root, t)
	if err != nil {
		return fmt.Errorf("fan-in task %s: %w", t.ID, err)
	}
	if tg.Wait != "" {
		k.skip(t.ID, tg.Wait)
		return nil
	}
	if br.HeadSHA == "" {
		k.skip(t.ID, "no recorded head commit")
		return nil
	}
	moved, err := tg.Moved(ctx, root, br)
	if err != nil {
		return fmt.Errorf("compare fan-in task %s with its dependencies: %w", t.ID, err)
	}
	if !moved {
		return nil
	}
	landed := tg.Landed || tg.Upstream != nil
	for _, p := range tg.Parents {
		landed = landed || p.Landed
	}
	if landed {
		k.claims().Logf("%s: a dependency landed; restacking onto %s (%s)", t.ID, tg.Onto, claimwork.Short(tg.BaseSHA))
	} else {
		// KP4/KP5: a fan-in that still merges cleanly with every parent is left alone.
		var conflicts []string
		for _, p := range tg.Parents {
			files, err := gitx.MergeConflicts(ctx, root, p.Head, br.HeadSHA)
			if err != nil {
				return fmt.Errorf("conflict check of %s against %s: %w", t.ID, p.Branch, err)
			}
			if len(files) > 0 {
				conflicts = append(conflicts, fmt.Sprintf("%s (%s)", p.Branch, strings.Join(files, ", ")))
			}
		}
		if len(conflicts) == 0 {
			return nil
		}
		k.claims().Logf("%s: conflicts with %s; restacking onto %s (%s)", t.ID, strings.Join(conflicts, "; "), tg.Onto, claimwork.Short(tg.BaseSHA))
	}
	// The resolver and the re-publish must not run for a task merged since the sync.
	if landed, err := k.landedMeanwhile(ctx, t.ID, "restacking it"); err != nil || landed {
		return err
	}
	return k.claims().WithClaim(ctx, t.ID, t.Status, func() error { return k.restack(ctx, t, br, tg) })
}

// restack rebuilds the fan-in task on tg with the resolver for conflicts, then settles it.
// The worktree is held exclusively from the preflight through the merges, the replay and
// their conflict resolution or abort; the gate runs once it is released.
func (k *keeper) restack(ctx context.Context, t store.Task, br store.Branch, tg fanin.Target) error {
	// settle gates and publishes the result; it is set once the restack succeeded.
	var settle func() error
	err := k.lockRestack(ctx, t, br, func(lctx context.Context) error {
		if ok, err := k.claims().Preflight(lctx, t, br, tg.Onto); err != nil || !ok {
			return err
		}
		oldStart := br.StartSHA
		if oldStart == "" {
			oldStart = br.BaseSHA
		}
		tips := []string{tg.BaseSHA}
		for _, p := range tg.Merges() {
			tips = append(tips, p.Head)
		}
		baseCommits, err := k.baseCommits(lctx, br.HeadSHA, tips...)
		if err != nil {
			return err
		}

		old := br
		// undo puts the branch back and blocks the task; a block during the restack itself
		// (restack) is retried by later syncs.
		undo := func(ctx context.Context, restack bool, step string, files []string, detail string) error {
			if err := k.restore(ctx, old); err != nil {
				return fmt.Errorf("%s: restacking onto %s failed (%s: %s) and the branch could not be restored: %w", t.ID, tg.Onto, step, detail, err)
			}
			where := ""
			if len(files) > 0 {
				where = " in " + strings.Join(files, ", ")
			}
			reason := fmt.Sprintf("keeper: restacking fan-in task onto %s (%s) failed at %s%s: %s; the branch is unchanged. Resolve the conflict by hand, then run `mill task rebase %s` or `mill run --retry-blocked`",
				tg.Onto, claimwork.Short(tg.BaseSHA), step, where, detail, t.ID)
			if restack {
				return k.claims().BlockRestack(ctx, t, reason)
			}
			return k.claims().Block(ctx, t.ID, reason)
		}
		fail := func(step string, files []string, detail string) error { return undo(lctx, true, step, files, detail) }
		if err := k.clearStaleIndexLock(lctx, t.ID, br.Worktree); err != nil {
			return fail("clearing a stale index.lock", nil, err.Error())
		}

		// resolveErr carries the failed step of the resolver out of fanin.Restack.
		type resolveErr struct{ step, detail string }
		var failed *resolveErr
		resolver := func(ctx context.Context, stop fanin.Stop) error {
			k.claims().Logf("%s: stopped %s on conflicts in %s; running the resolver", t.ID, stop.Step, strings.Join(stop.Files, ", "))
			step, _, detail := k.resolve(ctx, t, br.Worktree, stop.Onto, baseCommits, stop.Files)
			if step != "" {
				failed = &resolveErr{step: step, detail: detail}
				return errors.New(detail)
			}
			return nil
		}
		fr, err := fanin.Restack(lctx, fanin.Options{Branch: br, Target: tg, Resolve: resolver})
		var ce *fanin.ConflictError
		switch {
		case errors.As(err, &ce) && failed != nil:
			return fail(failed.step+" ("+ce.Step+")", ce.Files, failed.detail)
		case errors.As(err, &ce):
			return fail(ce.Step, ce.Files, err.Error())
		case err != nil:
			return fail("the restack", nil, err.Error())
		}

		br.Base, br.BaseSHA, br.StartSHA, br.HeadSHA = tg.Base, tg.BaseSHA, fr.StartSHA, fr.Head
		// The gate reads the worktree under its own lock; lctx no longer holds it by then.
		settle = func() error {
			return k.settle(ctx, t, old, br, restacked{onto: tg.Onto, tip: tg.BaseSHA, oldStart: oldStart, agent: fr.Resolved, rerere: fr.Rerere},
				func(step string, files []string, detail string) error { return undo(ctx, false, step, files, detail) })
		}
		return nil
	})
	if err != nil || settle == nil {
		return err
	}
	return settle()
}
