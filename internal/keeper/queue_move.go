package keeper

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/restack"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/taskmove"
)

// moveQueued is the drain's Move (approvalq.Options.Move): it moves the claimed task t, whose
// publish conflicts with the base branch, as taskmove.Move does with a resolver, but with the
// keeper's claims worker, gate-slot settings and attempt origin (store.OriginKeepResolve),
// which taskmove.Resolver cannot be given. A fan-in restack never resolves.
func (k *keeper) moveQueued(ctx context.Context, t store.Task) error {
	deps, err := k.Store.TaskDeps(ctx, t.ID)
	if err != nil {
		return err
	}
	var unlanded []store.Task
	for _, d := range deps {
		dt, err := k.Store.GetTask(ctx, d)
		if err != nil {
			return err
		}
		if dt.Status != store.TaskLanded {
			unlanded = append(unlanded, dt)
		}
	}
	if len(unlanded) > 0 && len(deps) > 1 {
		_, err := taskmove.Move(ctx, k.Store, k.Cfg, k.Paths, t, nil)
		return err
	}
	br, err := k.Store.GetBranch(ctx, t.ID)
	if err != nil {
		return fmt.Errorf("read the branch of %s: %w", t.ID, err)
	}
	tg := restack.Target{Onto: k.Cfg.BaseBranch, Landed: len(unlanded) == 0}
	if tg.Landed {
		if tg.OntoSHA, err = taskmove.CurrentBaseTip(ctx, k.Cfg, k.Paths.Root); err != nil {
			return err
		}
	} else {
		db, err := k.Store.GetBranch(ctx, unlanded[0].ID)
		if err != nil {
			return fmt.Errorf("read the branch of dependency %s: %w", unlanded[0].ID, err)
		}
		tg.Onto = db.Name
		if tg.OntoSHA, err = gitx.RevParse(ctx, k.Paths.Root, db.Name); err != nil {
			return fmt.Errorf("dependency branch %q: %w", db.Name, err)
		}
	}
	if err := taskmove.CheckWorktree(ctx, br); err != nil {
		return err
	}
	head, err := gitx.RevParse(ctx, br.Worktree, "HEAD")
	if err != nil {
		return err
	}
	if head != br.HeadSHA {
		return fmt.Errorf("branch %s is at %s but mill recorded head %s; reset it to the recorded head before rebasing", br.Name, strx.ShortN(head, 10), strx.ShortN(br.HeadSHA, 10))
	}

	claims := k.claims()
	// The drain records the block of a failed move, and lists it, itself.
	claims.OnBlocked, claims.Step = nil, nil
	o := restack.Options{
		Pipeline: k.Pipeline, Store: k.Store, Cfg: k.Cfg, Claims: claims, Origin: store.OriginKeepResolve, Verify: true, Now: k.Now,
		Gate: func(ctx context.Context, t store.Task, br store.Branch) (gate.Result, error) {
			return publish.GateAtHead(ctx, claims.PublishOptions(t.ID), t, br, "rebase")
		},
	}
	res, noSlot, err := restack.MoveWithSlot(ctx, o, t, br, tg, k.TryAgent)
	if err != nil {
		return err
	}
	if noSlot {
		return fmt.Errorf("moving %s onto %s needs the resolver, but %w", t.ID, tg.Onto, taskmove.ErrNoAgentSlot)
	}
	if res.Blocked {
		// A queued approval is not a restack block, which a later sync would restore. A task
		// the verifier sent back is already pending with its findings.
		if !res.SentBack && !claimwork.RestackBlocked(t) {
			if err := k.Store.SetTaskStatus(ctx, t.ID, store.TaskBlocked, "", res.Reason); err != nil {
				return fmt.Errorf("block %s (%s): %w", t.ID, res.Reason, err)
			}
		}
		return &taskmove.BlockedError{Task: t.ID, Reason: res.Reason, SentBack: res.SentBack}
	}
	if res.UpToDate {
		return nil
	}
	goalID, _ := store.SplitTaskID(t.ID)
	_, err = k.Store.AppendEvent(ctx, "task-rebased", goalID, t.ID, map[string]any{"old_start": res.OldStart, "new_start": res.New.StartSHA})
	return err
}
