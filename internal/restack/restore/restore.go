// Package restore puts a task branch back at its old head after a failed restack. It is the
// one restore-after-failure of mill: restack (and through it keeper) and fanin call it. It
// lives apart from package restack because fanin cannot import restack (restack imports
// pipeline, which imports fanin); it imports only gitx, store and strx.
//
// Callers restore with a context that outlives a cancel (context.WithoutCancel), so a Ctrl-C
// never leaves the worktree detached or with a rebase or merge in progress, and hold the
// worktree lock throughout.
package restore

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// Options says how far a restore goes.
type Options struct {
	// Store, when set, records the branch back at its old head once the worktree is restored.
	Store *store.Store
	// Force also aborts a merge in progress, checks the branch out when the worktree is off
	// it and resets the worktree even when it is already at the old head, as a fan-in restack
	// (which merges on a detached HEAD) needs.
	Force bool
}

// Worktree is Locked holding the worktree of br (re-entering a lock ctx already holds).
func Worktree(ctx context.Context, br store.Branch, o Options) error {
	ctx, unlock, err := gitx.LockWorktree(ctx, br.Worktree)
	if err != nil {
		return err
	}
	defer unlock()
	return Locked(ctx, br, o)
}

// Locked aborts a rebase (and with o.Force a merge) in progress, resets the worktree to br's
// head, checks it is a clean checkout of the branch there and, with o.Store, records br. ctx
// holds the worktree.
func Locked(ctx context.Context, br store.Branch, o Options) error {
	wt := br.Worktree
	if o.Force {
		if ok, err := gitx.GitPathExists(ctx, wt, "MERGE_HEAD"); err != nil {
			return err
		} else if ok {
			if err := gitx.MergeAbort(ctx, wt); err != nil {
				return err
			}
		}
	}
	in, err := gitx.RebaseInProgress(ctx, wt)
	if err != nil {
		return err
	}
	if in {
		if err := gitx.RebaseAbort(ctx, wt); err != nil {
			return err
		}
	}
	reset := true
	if o.Force {
		if !gitx.IsWorktreeOn(ctx, wt, br.Name) {
			if _, err := gitx.Run(ctx, wt, "checkout", "-q", "-f", br.Name); err != nil {
				return fmt.Errorf("check out %s in %s: %w", br.Name, wt, err)
			}
		}
	} else {
		head, err := gitx.RevParse(ctx, wt, "HEAD")
		if err != nil {
			return fmt.Errorf("read the head of %s: %w", br.Name, err)
		}
		reset = head != br.HeadSHA
	}
	if reset {
		if _, err := gitx.Run(ctx, wt, "reset", "-q", "--hard", br.HeadSHA); err != nil {
			return fmt.Errorf("reset %s to %s: %w", br.Name, strx.Short(br.HeadSHA), err)
		}
	}
	head, err := gitx.RevParse(ctx, wt, "HEAD")
	if err != nil {
		return fmt.Errorf("read the head of %s: %w", br.Name, err)
	}
	if o.Force {
		if head != br.HeadSHA || !gitx.IsWorktreeOn(ctx, wt, br.Name) {
			return fmt.Errorf("worktree %s is not on %s at %s after the restore; check it out by hand", wt, br.Name, strx.Short(br.HeadSHA))
		}
	} else {
		if head != br.HeadSHA {
			return fmt.Errorf("branch %s is at %s, not at its old head %s; reset it with `git reset --hard %s` in %s",
				br.Name, strx.Short(head), strx.Short(br.HeadSHA), br.HeadSHA, wt)
		}
		if !gitx.IsWorktreeOn(ctx, wt, br.Name) {
			return fmt.Errorf("worktree %s is not on %s after the restore; run `git checkout %s` in it", wt, br.Name, br.Name)
		}
	}
	dirty, err := gitx.HasChanges(ctx, wt)
	if err != nil {
		return err
	}
	if dirty {
		return fmt.Errorf("worktree %s has changes after the restore; inspect it with `git status`", wt)
	}
	if o.Store != nil {
		if err := o.Store.SetBranchHead(ctx, br); err != nil {
			return fmt.Errorf("record %s back at %s: %w", br.Name, strx.Short(br.HeadSHA), err)
		}
	}
	return nil
}
