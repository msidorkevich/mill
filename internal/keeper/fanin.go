package keeper

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/fanin"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/restack"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// restackFanIn keeps a task with several dependencies on top of them. When a parent moved or
// landed (fanin.Target.Moved), the task is restacked if a parent landed or a parent's tip
// conflicts with its head; otherwise it is left alone. The restack resets the branch to the
// deepest parent (or the remote base branch when that parent landed), merges the other parents
// that have not landed and replays the task's own commits. Conflicts go to rerere, then the
// resolver agent; any failure puts the branch back and blocks the task, unless a conflict
// remains while a parent has not moved onto its own new base yet: then the task waits
// (Task.RestackWait) and every pass retries it, moved or not.
func (k *keeper) restackFanIn(ctx context.Context, t store.Task, br store.Branch) error {
	root := k.Paths.Root
	tg, err := fanin.Plan(ctx, k.Store, k.Cfg, root, t)
	if err != nil {
		return k.keepGoingFanIn(ctx, t.ID, err)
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
	blocked := claimwork.RestackBlocked(t)
	if !moved && t.RestackWait != "" {
		// It waited for a parent to move: every pass retries it, moved or not.
		k.claims().Logf("%s: %s; restacking onto %s (%s) again", t.ID, t.RestackWait, tg.Onto, strx.Short(tg.BaseSHA))
		return k.withClaim(ctx, t.ID, t.Status, func() error { return k.restack(ctx, t, br, tg) })
	}
	if !moved {
		if claimwork.FlakyHeld(t, br) {
			k.skip(t.ID, "its gate was flaky at this head")
			return nil
		}
		if blocked {
			// The dependencies are back where the task starts: nothing to restack.
			return k.withClaim(ctx, t.ID, t.Status, func() error { return k.unblock(ctx, t) })
		}
		k.skip(t.ID, "fan-in task: its dependencies have not moved since its last restack")
		return nil
	}
	landed := tg.Landed || tg.Upstream != nil
	for _, p := range tg.Parents {
		landed = landed || p.Landed
	}
	if landed {
		k.claims().Logf("%s: a dependency landed; restacking onto %s (%s)", t.ID, tg.Onto, strx.Short(tg.BaseSHA))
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
		switch {
		case len(conflicts) > 0:
			k.claims().Logf("%s: conflicts with %s; restacking onto %s (%s)", t.ID, strings.Join(conflicts, "; "), tg.Onto, strx.Short(tg.BaseSHA))
		case blocked:
			k.claims().Logf("%s: blocked by a restack; restacking onto %s (%s) again", t.ID, tg.Onto, strx.Short(tg.BaseSHA))
		case t.RestackWait != "":
			k.claims().Logf("%s: %s; restacking onto %s (%s) again", t.ID, t.RestackWait, tg.Onto, strx.Short(tg.BaseSHA))
		default:
			k.skip(t.ID, "fan-in task: merges cleanly with every dependency")
			return nil
		}
	}
	return k.withClaim(ctx, t.ID, t.Status, func() error { return k.restack(ctx, t, br, tg) })
}

// keepGoingFanIn skips fan-in task id, whose restack target could not be worked out because of
// err (for example, its goal's plan is unreadable), and reports it once per pass: the other
// tasks go on. Once ctx is cancelled err is returned.
func (k *keeper) keepGoingFanIn(ctx context.Context, id string, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("fan-in task %s: %w", id, err)
	}
	if k.fanInBad[id] {
		return nil
	}
	if k.fanInBad != nil { // nil outside a pass
		k.fanInBad[id] = true
	}
	k.skip(id, fmt.Sprintf("cannot tell what to restack it onto: %v", err))
	return nil
}

// restack rebuilds the fan-in task on tg with the resolver for conflicts, then settles it.
// The worktree is held exclusively from the preflight through the merges, the replay and
// their conflict resolution or abort; the gate runs once it is released.
func (k *keeper) restack(ctx context.Context, t store.Task, br store.Branch, tg fanin.Target) (err error) {
	// settle gates and publishes the result; it is set once the restack succeeded.
	var settle func() error
	// Another step of the pass may have landed it since it was read.
	if err := k.claims().Gone(ctx, t.ID); err != nil {
		return err
	}
	// Gates and publishes deferred to the background start only once this returned, and set
	// their own phase.
	defer func() {
		err = k.ops().ClearMovePhase(ctx, t.ID, err)
	}()
	err = k.lockRestack(ctx, t, br, func(lctx context.Context) error {
		if ok, err := k.claims().Preflight(lctx, t, br, tg.Onto); err != nil || !ok {
			return err
		}
		if err := k.ops().SetMovePhase(lctx, t.ID, store.MovePhaseRebasing(tg.Onto)); err != nil {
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
			return k.undo(ctx, t, old, restack, "restacking fan-in task onto "+tg.Onto, tg.BaseSHA, step, files, detail)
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
		if errors.As(err, &ce) && (failed == nil || !strings.HasPrefix(failed.step, noSlotStep)) && t.Status != store.TaskBlocked {
			// A conflict while a parent has yet to move onto its own new base may go away once it
			// has: the task waits instead of blocking.
			p, perr := fanin.UnmovedParent(lctx, k.Store, k.Cfg, k.Paths.Root, t)
			if perr != nil {
				if rerr := restack.Restore(lctx, k.Store, old); rerr != nil {
					return fmt.Errorf("%s: restacking fan-in task onto %s conflicted at %s and the branch could not be restored: %w", t.ID, tg.Onto, ce.Step, rerr)
				}
				return fmt.Errorf("restack %s onto %s conflicted at %s; telling whether a parent has yet to move failed: %w; the branch is unchanged, fix the cause and run `mill keep` again", t.ID, tg.Onto, ce.Step, perr)
			}
			if p != "" {
				return k.waitRestack(lctx, t, old, "restacking fan-in task onto "+tg.Onto,
					fmt.Sprintf("waiting to restack: parent %s has not moved onto its new base yet (conflict at %s in %s)", p, ce.Step, strings.Join(ce.Files, ", ")))
			}
		}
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
