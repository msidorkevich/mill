package integrate

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// git runs git in dir with a fixed identity and returns its trimmed output.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRepo makes a temporary git repo with one commit on main and returns its path and head.
func newRepo(t *testing.T) (repo, head string) {
	t.Helper()
	repo = t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-q", "-m", "base")
	return repo, git(t, repo, "rev-parse", "HEAD")
}

// branch creates name off from with file set to content.
func branch(t *testing.T, repo, from, name, file, content string) {
	t.Helper()
	git(t, repo, "checkout", "-q", "-b", name, from)
	if err := os.WriteFile(filepath.Join(repo, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-q", "-m", name)
	git(t, repo, "checkout", "-q", "main")
}

// assertRemoved fails unless dir is gone and git no longer lists it as a worktree.
func assertRemoved(t *testing.T, repo, dir string) {
	t.Helper()
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree directory %s still exists (stat: %v)", dir, err)
	}
	listed, err := worktreeListed(context.Background(), repo, dir)
	if err != nil {
		t.Fatal(err)
	}
	if listed {
		t.Fatalf("git worktree list still lists %s:\n%s", dir, git(t, repo, "worktree", "list"))
	}
}

func TestWorktreeAddCreatesDetachedWorktreeAndRemoveDeletesIt(t *testing.T) {
	t.Parallel()
	repo, head := newRepo(t)
	parent := filepath.Join(t.TempDir(), "nested", "parent")
	var mu sync.Mutex
	w, err := Add(context.Background(), repo, parent, "x-", head, &mu)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(w.Dir()) != parent || !strings.HasPrefix(filepath.Base(w.Dir()), "x-") {
		t.Fatalf("Dir() = %s, want x-* under %s", w.Dir(), parent)
	}
	if got := git(t, w.Dir(), "rev-parse", "HEAD"); got != head {
		t.Fatalf("worktree HEAD = %s, want %s", got, head)
	}
	if out := git(t, w.Dir(), "branch", "--show-current"); out != "" {
		t.Fatalf("worktree is on branch %q, want detached", out)
	}
	if err := w.Remove(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertRemoved(t, repo, w.Dir())
}

func TestWorktreeAddFailureRemovesTheDirectory(t *testing.T) {
	t.Parallel()
	repo, _ := newRepo(t)
	parent := t.TempDir()
	_, err := Add(context.Background(), repo, parent, "x-", "no-such-ref", nil)
	if err == nil || !strings.Contains(err.Error(), "add a throwaway worktree at no-such-") {
		t.Fatalf("Add error = %v, want the add failure", err)
	}
	entries, rerr := os.ReadDir(parent)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if len(entries) != 0 {
		t.Fatalf("%s holds %v after a failed add, want nothing", parent, entries)
	}
}

func TestWorktreeRemoveWorksWithCancelledContext(t *testing.T) {
	t.Parallel()
	repo, head := newRepo(t)
	w, err := Add(context.Background(), repo, t.TempDir(), "x-", head, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := w.Remove(ctx); err != nil {
		t.Fatal(err)
	}
	assertRemoved(t, repo, w.Dir())
}

func TestWorktreeRemoveWhenDirectoryAlreadyGone(t *testing.T) {
	t.Parallel()
	repo, head := newRepo(t)
	w, err := Add(context.Background(), repo, t.TempDir(), "x-", head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(w.Dir()); err != nil {
		t.Fatal(err)
	}
	if err := w.Remove(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertRemoved(t, repo, w.Dir())
}

func TestWorktreeResetDiscardsChangesAndUntrackedFiles(t *testing.T) {
	t.Parallel()
	repo, head := newRepo(t)
	branch(t, repo, head, "b", "b.txt", "b\n")
	for _, mode := range []CleanMode{CleanUntracked, CleanNested} {
		w, err := Add(context.Background(), repo, t.TempDir(), "x-", "b", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(w.Dir(), "junk.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(w.Dir(), "f.txt"), []byte("changed"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := w.Reset(context.Background(), head, mode); err != nil {
			t.Fatal(err)
		}
		if got := git(t, w.Dir(), "rev-parse", "HEAD"); got != head {
			t.Fatalf("mode %d: HEAD = %s, want %s", mode, got, head)
		}
		if st := git(t, w.Dir(), "status", "--porcelain", "--ignored"); st != "" {
			t.Fatalf("mode %d: status after Reset = %q, want clean", mode, st)
		}
		if err := w.Remove(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMergeAllMergesInOrder(t *testing.T) {
	t.Parallel()
	repo, head := newRepo(t)
	branch(t, repo, head, "a", "a.txt", "a\n")
	branch(t, repo, head, "b", "b.txt", "b\n")
	w, err := Add(context.Background(), repo, t.TempDir(), "x-", head, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := w.Remove(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	c, err := w.MergeAll(context.Background(), []Branch{{Ref: "a", Message: "merge a"}, {Ref: "b", Message: "merge b"}})
	if err != nil || c != nil {
		t.Fatalf("MergeAll = %+v, %v, want no conflict", c, err)
	}
	if got := git(t, w.Dir(), "log", "--format=%s", "-2"); got != "merge b\nmerge a" {
		t.Fatalf("merge commits = %q, want merge b then merge a", got)
	}
}

func TestMergeAllReportsConflictingBranchIndexAndFiles(t *testing.T) {
	t.Parallel()
	repo, head := newRepo(t)
	branch(t, repo, head, "a", "f.txt", "a\n")
	branch(t, repo, head, "other", "o.txt", "o\n")
	branch(t, repo, head, "b", "f.txt", "b\n")
	w, err := Add(context.Background(), repo, t.TempDir(), "x-", head, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := w.Remove(context.Background()); err != nil {
			t.Error(err)
		}
		assertRemoved(t, repo, w.Dir())
	}()
	c, err := w.MergeAll(context.Background(), []Branch{{Ref: "a", Message: "m a"}, {Ref: "other", Message: "m o"}, {Ref: "b", Message: "m b"}})
	if err != nil {
		t.Fatal(err)
	}
	if c == nil || c.Index != 2 || !slices.Equal(c.Files, []string{"f.txt"}) {
		t.Fatalf("conflict = %+v, want index 2 in f.txt", c)
	}
}

func TestMergeAllErrorNamesTheRef(t *testing.T) {
	t.Parallel()
	repo, head := newRepo(t)
	w, err := Add(context.Background(), repo, t.TempDir(), "x-", head, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := w.Remove(context.Background()); err != nil {
			t.Error(err)
		}
		assertRemoved(t, repo, w.Dir())
	}()
	c, err := w.MergeAll(context.Background(), []Branch{{Ref: "no-such-branch", Message: "m"}})
	if err == nil || c != nil || !strings.Contains(err.Error(), "merge no-such-branch") {
		t.Fatalf("MergeAll = %+v, %v, want an error naming no-such-branch", c, err)
	}
}
