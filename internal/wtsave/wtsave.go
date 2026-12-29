// Package wtsave saves the uncommitted changes of a task's worktree as a patch and resets the
// worktree, so a stopped or interrupted attempt leaves nothing behind that a later attempt
// would trip over, and its work can be offered to the next implementer attempt.
package wtsave

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
)

// EventKind is the kind of the event Save records.
const EventKind = "worktree-saved"

// Saved is what Save did.
type Saved struct {
	Patch   string   // absolute path of the patch written
	Files   []string // changed and untracked paths in the patch
	Aborted string   // "merge" or "rebase" when an operation left halfway was aborted
	Saved   bool     // false when the worktree was clean and nothing was done
}

// Save writes the uncommitted and untracked changes of worktree wt (gitignored files aside)
// to <runs>/<taskID>/a<N>/uncommitted-<k>.patch, aborts a merge or rebase left halfway,
// resets wt to head (HEAD when head is "") and removes untracked files, then records a
// worktree-saved event. N is the task's highest attempt number. A clean worktree with no
// operation halfway is left alone and Saved is false. Save ignores the cancellation of ctx, so
// an interrupted run still saves and resets.
func Save(ctx context.Context, s *store.Store, runs, taskID, wt, head, reason string) (Saved, error) {
	ctx = context.WithoutCancel(ctx)
	if head == "" {
		head = "HEAD"
	}
	n, err := s.MaxAttemptN(ctx, taskID)
	if err != nil {
		return Saved{}, fmt.Errorf("save worktree of %s: read its attempt number: %w; check the database and retry", taskID, err)
	}
	lctx, unlock, err := gitx.LockWorktree(ctx, wt)
	if err != nil {
		return Saved{}, fmt.Errorf("save worktree %s: %w; retry when no other mill command uses it", wt, err)
	}
	sha, err := gitx.RevParse(lctx, wt, head)
	if err != nil {
		unlock()
		return Saved{}, fmt.Errorf("save worktree %s: resolve %s: %w; check that the commit exists in the worktree", wt, head, err)
	}
	head = sha
	saved, err := saveLocked(lctx, runs, taskID, wt, head, n)
	unlock()
	if err != nil || !saved.Saved {
		return saved, err
	}
	data := store.WorktreeSavedData{Attempt: n, Reason: reason, Patch: saved.Patch, Files: saved.Files, Head: head, Aborted: saved.Aborted}
	if _, err := s.AppendEvent(ctx, "worktree-saved", "", taskID, data); err != nil {
		return saved, fmt.Errorf("record the saved worktree of %s (patch %s): %w; the patch is kept, apply it by hand with `git apply` if needed", taskID, saved.Patch, err)
	}
	return saved, nil
}

func saveLocked(ctx context.Context, runs, taskID, wt, head string, n int) (Saved, error) {
	op, autoMerge, err := halfway(ctx, wt)
	if err != nil {
		return Saved{}, err
	}
	patch, files, err := buildPatch(ctx, wt)
	if err != nil {
		return Saved{}, err
	}
	if len(files) == 0 && op == "" && !autoMerge {
		return Saved{}, nil
	}
	path, err := writePatch(runs, taskID, n, patch)
	if err != nil {
		return Saved{}, err
	}
	saved := Saved{Patch: path, Files: files, Aborted: op, Saved: true}
	switch op {
	case "merge":
		if _, err := gitx.Run(ctx, wt, "merge", "--abort"); err != nil {
			return saved, fmt.Errorf("abort the merge left halfway in %s: %w; the changes are saved in %s, run `git merge --abort` there by hand", wt, err, path)
		}
	case "rebase":
		if _, err := gitx.Run(ctx, wt, "rebase", "--abort"); err != nil {
			return saved, fmt.Errorf("abort the rebase left halfway in %s: %w; the changes are saved in %s, run `git rebase --abort` there by hand", wt, err, path)
		}
	}
	if _, err := gitx.Run(ctx, wt, "reset", "-q", "--hard", head); err != nil {
		return saved, fmt.Errorf("reset worktree %s to %s: %w; the changes are saved in %s, reset it by hand with `git reset --hard %s` there", wt, head, err, path, head)
	}
	if _, err := gitx.Run(ctx, wt, "clean", "-q", "-f", "-d"); err != nil {
		return saved, fmt.Errorf("remove untracked files from worktree %s: %w; the changes are saved in %s, remove them by hand with `git clean -fd` there", wt, err, path)
	}
	if ok, err := gitx.GitPathExists(ctx, wt, "AUTO_MERGE"); err != nil {
		return saved, fmt.Errorf("check for AUTO_MERGE in %s after the reset: %w; remove it by hand with `git update-ref -d AUTO_MERGE` there", wt, err)
	} else if ok {
		if _, err := gitx.Run(ctx, wt, "update-ref", "-d", "AUTO_MERGE"); err != nil {
			return saved, fmt.Errorf("remove AUTO_MERGE from %s: %w; remove it by hand with `git update-ref -d AUTO_MERGE` there", wt, err)
		}
	}
	return saved, nil
}

// halfway reports the operation left halfway in wt ("rebase", "merge" or "") and whether an
// AUTO_MERGE ref is left without a merge in progress.
func halfway(ctx context.Context, wt string) (op string, autoMerge bool, err error) {
	rebase, err := gitx.RebaseInProgress(ctx, wt)
	if err != nil {
		return "", false, fmt.Errorf("check for a rebase left halfway in %s: %w; check that it is a git worktree", wt, err)
	}
	merge, err := gitx.GitPathExists(ctx, wt, "MERGE_HEAD")
	if err != nil {
		return "", false, fmt.Errorf("check for a merge left halfway in %s: %w; check that it is a git worktree", wt, err)
	}
	auto, err := gitx.GitPathExists(ctx, wt, "AUTO_MERGE")
	if err != nil {
		return "", false, fmt.Errorf("check for AUTO_MERGE in %s: %w; check that it is a git worktree", wt, err)
	}
	switch {
	case rebase:
		return "rebase", auto, nil
	case merge:
		return "merge", false, nil
	}
	return "", auto, nil
}

// buildPatch returns the binary diff from HEAD to wt's working tree, untracked files included,
// and the paths it changes. It stages into a temporary index, so the real index is untouched.
func buildPatch(ctx context.Context, wt string) (string, []string, error) {
	dir, err := os.MkdirTemp("", "mill-wtsave-")
	if err != nil {
		return "", nil, fmt.Errorf("create a temporary index for %s: %w; check that the temporary directory is writable", wt, err)
	}
	defer os.RemoveAll(dir)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	if _, err := gitEnv(ctx, wt, env, "read-tree", "HEAD"); err != nil {
		return "", nil, fmt.Errorf("read HEAD of %s into a temporary index: %w; check that the worktree has a commit checked out", wt, err)
	}
	if _, err := gitEnv(ctx, wt, env, "add", "-A"); err != nil {
		return "", nil, fmt.Errorf("stage the changes of %s in a temporary index: %w; check the worktree's files", wt, err)
	}
	names, err := gitEnv(ctx, wt, env, "diff", "--cached", "--name-only", "-z", "HEAD")
	if err != nil {
		return "", nil, fmt.Errorf("list the changes of %s: %w; check that it is a git worktree", wt, err)
	}
	var files []string
	for _, f := range strings.Split(names, "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return "", nil, nil
	}
	patch, err := gitEnv(ctx, wt, env, "diff", "--cached", "--binary", "HEAD")
	if err != nil {
		return "", nil, fmt.Errorf("build the patch of %s: %w; check that it is a git worktree", wt, err)
	}
	return patch, files, nil
}

// gitEnv runs git in dir with env added to the environment and returns its stdout unchanged.
func gitEnv(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := gitx.Command(ctx, args...)
	cmd.Dir = dir
	cmd.Env = append(gitFreeEnv(), env...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}

// gitFreeEnv is the environment without variables that point git at another repository or
// index, and with prompts off.
func gitFreeEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		switch name, _, _ := strings.Cut(kv, "="); name {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_PREFIX", "GIT_NAMESPACE", "GIT_TERMINAL_PROMPT":
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0")
}

// writePatch writes patch to the first free <runs>/<taskID>/a<n>/uncommitted-<k>.patch.
func writePatch(runs, taskID string, n int, patch string) (string, error) {
	dir, err := filepath.Abs(filepath.Join(runs, taskID, fmt.Sprintf("a%d", n)))
	if err != nil {
		return "", fmt.Errorf("resolve the run directory of %s: %w; the worktree was not reset", taskID, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create %s for the worktree patch: %w; the worktree was not reset, check that the directory is writable", dir, err)
	}
	for k := 1; ; k++ {
		path := filepath.Join(dir, fmt.Sprintf("uncommitted-%d.patch", k))
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("create the worktree patch %s: %w; the worktree was not reset, check that the directory is writable", path, err)
		}
		if _, err := f.WriteString(patch); err != nil {
			f.Close()
			return "", fmt.Errorf("write the worktree patch %s: %w; the worktree was not reset, free disk space and retry", path, err)
		}
		if err := f.Close(); err != nil {
			return "", fmt.Errorf("write the worktree patch %s: %w; the worktree was not reset, free disk space and retry", path, err)
		}
		return path, nil
	}
}

// Offered returns the patch saved for the implementer attempt n of taskID: the newest
// worktree-saved event whose attempt is below n and at or after the highest earlier
// implementer attempt below n. A patch is so offered once, to the next implementer attempt.
// ok is false when there is none or its file is gone.
func Offered(ctx context.Context, s *store.Store, taskID string, n int) (patch string, files []string, ok bool, err error) {
	attempts, err := s.Attempts(ctx, taskID)
	if err != nil {
		return "", nil, false, fmt.Errorf("read the attempts of %s: %w; check the database and retry", taskID, err)
	}
	lo := 0
	for _, a := range attempts {
		if a.Role == store.RoleImplementer && a.N < n && a.N > lo {
			lo = a.N
		}
	}
	events, err := s.TaskEvents(ctx, taskID)
	if err != nil {
		return "", nil, false, fmt.Errorf("read the events of %s: %w; check the database and retry", taskID, err)
	}
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if e.Kind != EventKind {
			continue
		}
		var d store.WorktreeSavedData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return "", nil, false, fmt.Errorf("read worktree-saved event %d of %s: %w; check the database", e.Seq, taskID, err)
		}
		if d.Attempt >= n || d.Attempt < lo {
			continue
		}
		if _, err := os.Stat(d.Patch); errors.Is(err, os.ErrNotExist) {
			return "", nil, false, nil
		} else if err != nil {
			return "", nil, false, fmt.Errorf("check the saved patch %s of %s: %w; check that it is readable", d.Patch, taskID, err)
		}
		return d.Patch, d.Files, true, nil
	}
	return "", nil, false, nil
}
