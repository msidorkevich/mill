// Package integrate builds merged states of branches in a throwaway worktree and runs the gate
// there, with an optional single re-run of the failing commands.
package integrate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/msidorkevich/mill/internal/gitx"
)

// Worktree is a detached throwaway worktree of repo. Remove it when done.
type Worktree struct {
	repo string
	dir  string
	mu   sync.Locker // serializes the add and remove; nil means none
}

// Add creates parentDir if needed and a detached throwaway worktree of repo at at, in a new
// directory under parentDir named after prefix. If adding fails, the directory is removed. mu,
// when set, is held while the worktree is added and removed.
func Add(ctx context.Context, repo, parentDir, prefix, at string, mu sync.Locker) (*Worktree, error) {
	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", parentDir, err)
	}
	dir, err := os.MkdirTemp(parentDir, prefix)
	if err != nil {
		return nil, fmt.Errorf("create a throwaway worktree directory in %s: %w", parentDir, err)
	}
	w := &Worktree{repo: repo, dir: dir, mu: mu}
	if err := gitx.AddDetachedWorktree(ctx, repo, dir, at); err != nil {
		if rerr := w.remove(context.WithoutCancel(ctx)); rerr != nil {
			err = errors.Join(err, rerr)
		}
		return nil, fmt.Errorf("add a throwaway worktree at %s: %w", short(at), err)
	}
	return w, nil
}

// Dir is the path of the worktree.
func (w *Worktree) Dir() string { return w.dir }

// Remove removes the worktree and git's record of it, even when ctx is done.
func (w *Worktree) Remove(ctx context.Context) error {
	ctx = context.WithoutCancel(ctx)
	if w.mu != nil {
		w.mu.Lock()
		defer w.mu.Unlock()
	}
	return w.remove(ctx)
}

// remove is Remove without the lock.
func (w *Worktree) remove(ctx context.Context) error {
	var errs []error
	if listed, err := worktreeListed(ctx, w.repo, w.dir); err != nil {
		errs = append(errs, err)
	} else if listed {
		if err := gitx.RemoveWorktree(ctx, w.repo, w.dir); err != nil {
			errs = append(errs, err)
		}
	}
	if err := os.RemoveAll(w.dir); err != nil {
		errs = append(errs, err)
	}
	if err := gitx.PruneWorktrees(ctx, w.repo); err != nil {
		errs = append(errs, fmt.Errorf("prune worktrees: %w", err))
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("removing the throwaway worktree %s failed; remove it by hand (git worktree remove --force %s): %w", w.dir, w.dir, errors.Join(errs...))
}

// worktreeListed reports whether git records a worktree at dir.
func worktreeListed(ctx context.Context, repo, dir string) (bool, error) {
	out, err := gitx.Run(ctx, repo, "worktree", "list", "--porcelain")
	if err != nil {
		return false, fmt.Errorf("list worktrees: %w", err)
	}
	for _, l := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(l, "worktree "); ok && filepath.Clean(p) == filepath.Clean(dir) {
			return true, nil
		}
	}
	return false, nil
}

// CleanMode picks how Reset cleans the worktree.
type CleanMode int

const (
	// CleanUntracked runs `git clean -fdx`: untracked and ignored files, but not nested
	// repositories.
	CleanUntracked CleanMode = iota
	// CleanNested runs `git clean -ffdx`: also nested repositories.
	CleanNested
)

// Reset resets the worktree to at and removes every untracked and ignored file, holding the
// worktree exclusively (gitx.LockWorktree) while it runs.
func (w *Worktree) Reset(ctx context.Context, at string, clean CleanMode) error {
	lctx, unlock, err := gitx.LockWorktree(ctx, w.dir)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := gitx.Run(lctx, w.dir, "reset", "-q", "--hard", at); err != nil {
		return fmt.Errorf("reset the throwaway worktree %s to %s: %w", w.dir, short(at), err)
	}
	flag := "-fdx"
	if clean == CleanNested {
		flag = "-ffdx"
	}
	if _, err := gitx.Run(lctx, w.dir, "clean", "-q", flag); err != nil {
		return fmt.Errorf("clean the throwaway worktree %s: %w", w.dir, err)
	}
	return nil
}

// Branch is one branch MergeAll merges: a ref and the merge commit's message.
type Branch struct {
	Ref     string
	Message string
}

// Conflict is a merge conflict MergeAll met: the index of the branch in its list and the
// conflicting files.
type Conflict struct {
	Index int
	Files []string
}

// MergeAll merges branches into the worktree in order, holding it exclusively. It stops at
// the first conflict and returns it with a nil error; any other failure is an error naming
// the branch.
func (w *Worktree) MergeAll(ctx context.Context, branches []Branch) (*Conflict, error) {
	lctx, unlock, err := gitx.LockWorktree(ctx, w.dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	for i, b := range branches {
		err := gitx.Merge(lctx, w.dir, b.Ref, b.Message)
		var ce *gitx.ConflictError
		if errors.As(err, &ce) {
			return &Conflict{Index: i, Files: ce.Files}, nil
		}
		if err != nil {
			return nil, fmt.Errorf("merge %s in %s: %w", b.Ref, w.dir, err)
		}
	}
	return nil, nil
}

// short abbreviates a commit SHA for messages.
func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}
