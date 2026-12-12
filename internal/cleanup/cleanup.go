// Package cleanup removes what a landed task leaves behind: its worktree, its local branch and,
// optionally, its review branch on the remote. `mill clean` and the syncer share it. It claims
// the task (store.ClaimTasks) while it changes it and leaves a busy task alone.
package cleanup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// Options configure the cleanup of one task.
type Options struct {
	Store *store.Store
	Root  string // the repository root
	// Remote names the git remote holding review branches; with DeleteRemote the task's
	// review branch is deleted there while it is still at the published commit.
	Remote       string
	DeleteRemote bool
	// DryRun reports what would be done and changes nothing.
	DryRun bool
	// KeepDirty keeps a worktree with uncommitted changes, and so the task's branch, and
	// reports it in Result.Kept.
	KeepDirty bool
	// Out receives one line per action, in the format of `mill clean`; nil discards.
	Out io.Writer
	// Claimer claims the task while it is cleaned up; required unless DryRun.
	Claimer store.Claimer
}

// Skip is a step that was not taken.
type Skip struct {
	Why string
	// Expected marks a skip that needs no attention: nothing was published, or the forge
	// already deleted the review branch.
	Expected bool
}

// Failure is a step that failed.
type Failure struct {
	Step string
	Err  error
}

// Result is what cleaning one task did (or, with DryRun, would do).
type Result struct {
	TaskID       string
	Worktree     string // the worktree removed, "" if none
	Branch       string // the local branch deleted, "" if none
	RemoteBranch string // the review branch deleted on the remote, "" if none
	// Kept explains why the worktree and branch were kept (KeepDirty); "" otherwise.
	Kept string
	// Busy says what holds the task when it was left alone because it is being worked on;
	// "" otherwise.
	Busy     string
	Skipped  []Skip
	Failures []Failure
}

// Cleaned reports whether anything was removed.
func (r Result) Cleaned() bool { return r.Worktree != "" || r.Branch != "" || r.RemoteBranch != "" }

// Task cleans up one landed task. A busy task is left alone and reported in Result.Busy.
// Step failures are collected in the result; an error means the task could not be claimed or
// its branch record could not be read.
func Task(ctx context.Context, o Options, id string) (r Result, err error) {
	if o.DryRun {
		return task(ctx, o, id)
	}
	err = o.Store.ClaimTasks(ctx, o.Claimer, []string{id})
	var busy *store.BusyError
	if errors.As(err, &busy) {
		return Result{TaskID: id, Busy: busy.Doing}, nil
	}
	if err != nil {
		return Result{TaskID: id}, err
	}
	defer func() {
		if rerr := o.Store.ReleaseClaims(context.WithoutCancel(ctx), o.Claimer, []string{id}); rerr != nil {
			err = errors.Join(err, rerr)
		}
	}()
	t, err := o.Store.GetTask(ctx, id)
	if err != nil {
		return Result{TaskID: id}, err
	}
	if t.Status != store.TaskLanded {
		r := Result{TaskID: id}
		r.Skipped = append(r.Skipped, Skip{Why: "no longer landed (now " + t.Status + "); left alone"})
		return r, nil
	}
	return task(ctx, o, id)
}

func task(ctx context.Context, o Options, id string) (Result, error) {
	r := Result{TaskID: id}
	b, err := o.Store.GetBranch(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		r.Skipped = append(r.Skipped, Skip{Why: "no branch recorded"})
		return r, nil
	}
	if err != nil {
		return r, err
	}
	verb := func(done, would string) string {
		if o.DryRun {
			return would
		}
		return done
	}
	say := func(format string, a ...any) {
		if o.Out != nil {
			fmt.Fprintf(o.Out, format, a...)
		}
	}
	step := func(err error, what string) bool {
		if err != nil {
			r.Failures = append(r.Failures, Failure{Step: what, Err: err})
			return false
		}
		return true
	}
	changed := false
	ok := true

	if b.Worktree != "" {
		if _, statErr := os.Stat(b.Worktree); statErr == nil {
			if o.KeepDirty {
				dirty, err := gitx.HasChanges(ctx, b.Worktree)
				if !step(err, "check worktree "+b.Worktree+" for uncommitted changes") {
					return r, nil
				}
				if dirty {
					r.Kept = fmt.Sprintf("worktree %s has uncommitted changes; kept it and branch %s. Commit or discard them, then run `mill clean`", b.Worktree, b.Name)
					return r, nil
				}
			}
			say("%s  %s worktree %s\n", id, verb("removed", "would remove"), b.Worktree)
			if !o.DryRun {
				ok = step(gitx.RemoveWorktree(ctx, o.Root, b.Worktree), "remove worktree")
			}
			if ok {
				r.Worktree = b.Worktree
			}
		}
		if ok {
			ok = removeTaskTmp(o, id, b, say, step)
		}
		changed = true
	}
	if ok && !o.DryRun {
		ok = step(gitx.PruneWorktrees(ctx, o.Root), "prune worktrees")
	}
	if ok && gitx.BranchExists(ctx, o.Root, b.Name) {
		say("%s  %s branch %s\n", id, verb("deleted", "would delete"), b.Name)
		if !o.DryRun {
			ok = step(gitx.DeleteBranch(ctx, o.Root, b.Name), "delete branch")
		}
		if ok {
			r.Branch = b.Name
			changed = true
		}
	}
	if ok && changed && !o.DryRun {
		ok = step(o.Store.MarkTaskCleaned(ctx, id, map[string]string{"branch": b.Name, "worktree": b.Worktree}), "record cleanup")
	}
	if ok && o.DeleteRemote {
		remote(ctx, o, b, &r, say, step)
	}
	return r, nil
}

// removeTaskTmp removes the attempt tmp directory of a landed task, <worktree root>/.tmp/<id>,
// when it exists. With DryRun it only reports it. It returns false when the removal failed.
// A worktree path that does not end in the id does not tell where the worktree root is: that
// is recorded as a failure and nothing is removed, but the rest of the cleanup goes on.
func removeTaskTmp(o Options, id string, b store.Branch, say func(string, ...any), step func(error, string) bool) bool {
	suffix := string(filepath.Separator) + filepath.FromSlash(id)
	root, found := strings.CutSuffix(filepath.Clean(b.Worktree), suffix)
	if !found {
		step(fmt.Errorf("worktree %s does not end in %s, so the worktree root is unknown; remove <worktree root>/.tmp/%s by hand if it exists", b.Worktree, suffix, id), "locate tmp dir")
		return true
	}
	tmp := filepath.Join(root, ".tmp", id)
	what := "remove tmp dir " + tmp
	_, err := os.Stat(tmp)
	if os.IsNotExist(err) {
		return true
	}
	if !step(err, what) {
		return false
	}
	if o.DryRun {
		say("%s  would remove tmp dir %s\n", id, tmp)
		return true
	}
	if !step(os.RemoveAll(tmp), what) {
		return false
	}
	say("%s  removed tmp dir %s\n", id, tmp)
	return true
}

// remote deletes a landed task's review branch when it is still at the published sha, or when
// it moved only by merges of landed or republished review branches of the same goal
// (mergedChildrenOnly). The delete is conditional on the sha it saw, so a concurrent push wins.
func remote(ctx context.Context, o Options, b store.Branch, r *Result, say func(string, ...any), step func(error, string) bool) {
	ref := b.PublishedRef
	if ref == "" || b.PublishedSHA == "" {
		r.Skipped = append(r.Skipped, Skip{Why: "never published; no remote branch to delete", Expected: true})
		return
	}
	sha, exists, err := gitx.RemoteBranchSHA(ctx, o.Root, o.Remote, ref)
	if !step(err, "look up "+ref+" on "+o.Remote) {
		return
	}
	switch {
	case !exists:
		r.Skipped = append(r.Skipped, Skip{Why: ref + " already deleted on " + o.Remote, Expected: true})
	case sha != b.PublishedSHA:
		why, err := mergedChildrenOnly(ctx, o, b, sha)
		if !step(err, "inspect the commits "+ref+" gained on "+o.Remote) {
			return
		}
		if why != "" {
			r.Skipped = append(r.Skipped, Skip{Why: ref + " moved on " + o.Remote + " (now " + strx.Short(sha) + ", published " + strx.Short(b.PublishedSHA) + "); left alone: " + why})
			return
		}
		deleteRemote(ctx, o, ref, sha, r, say, step)
	default:
		deleteRemote(ctx, o, ref, sha, r, say, step)
	}
}

// deleteRemote deletes ref on the remote while it is still at expected; with DryRun it only
// reports it.
func deleteRemote(ctx context.Context, o Options, ref, expected string, r *Result, say func(string, ...any), step func(error, string) bool) {
	switch {
	case o.DryRun:
		say("%s  would delete %s/%s\n", r.TaskID, o.Remote, ref)
		r.RemoteBranch = ref
	default:
		if step(gitx.DeleteReview(ctx, o.Root, o.Remote, ref, expected), "delete "+ref+" on "+o.Remote) {
			say("%s  deleted %s/%s\n", r.TaskID, o.Remote, ref)
			r.RemoteBranch = ref
		}
	}
}

// mergedChildrenOnly tells whether the review branch of b, now at sha on the remote, gained
// only merges of other review branches of the same goal that are landed or republished
// elsewhere: every commit in PublishedSHA..sha must be a merge whose first parent is the
// commit before it and whose other parents are each a recorded review head of such a task.
// It returns "" when so, and otherwise why not, naming the offending commit. An error means
// it could not tell.
func mergedChildrenOnly(ctx context.Context, o Options, b store.Branch, sha string) (string, error) {
	t, err := o.Store.GetTask(ctx, b.TaskID)
	if err != nil {
		return "", fmt.Errorf("read task %s: %w", b.TaskID, err)
	}
	goal := t.GoalID
	if err := gitx.FetchRemoteCommit(ctx, o.Root, o.Remote, b.PublishedRef, sha); err != nil {
		return "", err
	}
	anc, err := gitx.IsAncestor(ctx, o.Root, b.PublishedSHA, sha)
	if err != nil {
		return "", err
	}
	if !anc {
		return "the published commit " + strx.Short(b.PublishedSHA) + " is not an ancestor of " + strx.Short(sha) + " (the branch was rewritten)", nil
	}
	commits, err := gitx.FirstParentCommits(ctx, o.Root, b.PublishedSHA, sha)
	if err != nil {
		return "", err
	}
	if len(commits) == 0 {
		return "", fmt.Errorf("found no commits between %s and %s", strx.Short(b.PublishedSHA), strx.Short(sha))
	}
	// heads maps a recorded review head of a landed or republished task of the goal to the task.
	heads := map[string]string{}
	if goal != "" {
		rh, err := o.Store.GoalReviewHeads(ctx, goal)
		if err != nil {
			return "", err
		}
		for _, h := range rh {
			if h.TaskID == b.TaskID {
				continue
			}
			for _, s := range h.SHAs {
				if h.Status == store.TaskLanded || (h.Status == store.TaskPublished && h.PublishedSHA != s) {
					heads[s] = h.TaskID
				}
			}
		}
	}
	of := "goal " + goal
	if goal == "" {
		of = "its goal (" + b.TaskID + " has none)"
	}
	prev := b.PublishedSHA
	for _, c := range commits {
		switch {
		case len(c.Parents) < 2:
			return "commit " + strx.Short(c.SHA) + " is not a merge of a landed or republished review branch of " + of, nil
		case c.Parents[0] != prev:
			return "commit " + strx.Short(c.SHA) + " does not have " + strx.Short(prev) + " as its first parent", nil
		}
		for _, p := range c.Parents[1:] {
			if _, ok := heads[p]; !ok {
				return "commit " + strx.Short(c.SHA) + " is not a merge of a landed or republished review branch of " + of + " (" + strx.Short(p) + " is not one)", nil
			}
		}
		prev = c.SHA
	}
	return "", nil
}

// PruneEmptyDirs removes (or with dry, reports on out) every empty directory under top,
// bottom-up, keeping top itself, and returns how many it removed. A missing top is not an
// error. Symlinks are never followed: a symlink counts as content. A directory holding a .git
// entry (file or directory) is a git worktree or checkout: it counts as content and is never
// descended into.
func PruneEmptyDirs(out io.Writer, top string, dry bool) (int, error) {
	if _, err := os.Lstat(top); os.IsNotExist(err) {
		return 0, nil
	} else if err != nil {
		return 0, fmt.Errorf("inspect worktree root %s: %w", top, err)
	}
	n := 0
	if _, err := pruneEmptyDirs(out, top, top, dry, &n); err != nil {
		return n, fmt.Errorf("remove empty directories under %s: %w", top, err)
	}
	return n, nil
}

func pruneEmptyDirs(out io.Writer, top, dir string, dry bool, n *int) (bool, error) {
	if dir != top {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return false, nil
		} else if !os.IsNotExist(err) {
			return false, err
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	empty := true
	for _, e := range entries {
		if !e.IsDir() { // DirEntry type comes from lstat: symlinks are not dirs
			empty = false
			continue
		}
		sub := filepath.Join(dir, e.Name())
		subEmpty, err := pruneEmptyDirs(out, top, sub, dry, n)
		if err != nil {
			return false, err
		}
		if !subEmpty {
			empty = false
			continue
		}
		if dry {
			if out != nil {
				fmt.Fprintf(out, "would remove empty directory %s\n", sub)
			}
		} else {
			if err := os.Remove(sub); err != nil {
				return false, err
			}
			if out != nil {
				fmt.Fprintf(out, "removed empty directory %s\n", sub)
			}
		}
		*n++
	}
	return empty, nil
}
