package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// gitLockFile is the name, inside the git common dir, of the file whose flock serializes
// fetches and pushes of one repository across processes.
const gitLockFile = "mill-git.lock"

// gitLockPoll is how often a blocked git lock is retried.
const gitLockPoll = 20 * time.Millisecond

// gitLockTimeout bounds the wait for the git lock. It only guards against a hang: a fetch or
// push holding it normally finishes long before.
var gitLockTimeout = 10 * time.Minute

// withGitLock runs fn holding the fetch/push lock of the repository dir belongs to: the
// in-process mutex of repoLock, then an exclusive flock on <git common dir>/mill-git.lock.
// Concurrent fetches and pushes of one repository update the same refs and can fail with
// "cannot lock ref"; this runs them one at a time across mill processes. fn must not take
// the lock again.
func withGitLock(ctx context.Context, dir string, fn func() error) (err error) {
	mu := repoLock(ctx, dir)
	mu.Lock()
	defer mu.Unlock()
	path, err := gitLockPath(ctx, dir)
	if err != nil {
		return err
	}
	f, err := flockGit(ctx, path, gitLockPoll, gitLockTimeout)
	if err != nil {
		return err
	}
	defer func() {
		// Closing the descriptor releases the flock too; unlock first so the release does
		// not depend on close succeeding.
		uerr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		cerr := f.Close()
		if uerr != nil || cerr != nil {
			err = errors.Join(err, fmt.Errorf("release git lock %s: %w", path, errors.Join(uerr, cerr)))
		}
	}()
	// Fetch and push read every ref, including worktrees/<name>/HEAD of the linked worktrees.
	// A concurrent `git worktree add` writes those files, so git can see one half-made and
	// fail with "bad object worktrees/<name>/HEAD". Hold the worktree administration lock too
	// (always taken after this lock, never before it).
	unlockWT, err := lockWorktreeAdmin(ctx, dir)
	if err != nil {
		return err
	}
	defer unlockWT()
	return fn()
}

// gitLockPath returns <git common dir>/mill-git.lock for dir, the common dir made absolute
// and symlink-resolved like the repoLock key.
func gitLockPath(ctx context.Context, dir string) (string, error) {
	common, err := CommonDir(ctx, dir)
	if err != nil {
		return "", fmt.Errorf("lock git fetch/push of %s: find the git common dir: %w", dir, err)
	}
	if common, err = filepath.Abs(common); err != nil {
		return "", fmt.Errorf("lock git fetch/push of %s: %w", dir, err)
	}
	if resolved, err := filepath.EvalSymlinks(common); err == nil {
		common = resolved
	}
	return filepath.Join(common, gitLockFile), nil
}

// flockGit opens path (creating it if missing) and takes an exclusive flock on it, retrying
// every poll until it succeeds, timeout passes or ctx is done. The returned file holds the
// lock. The file is never deleted.
func flockGit(ctx context.Context, path string, poll, timeout time.Duration) (*os.File, error) {
	return flockExclusive(ctx, path, poll, timeout, flockMessages{
		open:     "open git lock file %s: %w",
		flock:    "flock git lock file %s: %w",
		timeout:  "git lock %s still held after %v: another mill process may be stuck in git fetch/push; stop it and retry",
		canceled: "wait for git lock %s: %w; another mill process is running git fetch/push",
	})
}
