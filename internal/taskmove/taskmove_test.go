package taskmove

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

func TestMain(m *testing.M) {
	if err := testenv.DisableGitMaintenance(); err != nil {
		panic(err)
	}
	storetest.UseTemplate()
	os.Exit(m.Run())
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func commitFile(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", name)
	git(t, dir, "commit", "-q", "-m", "add "+name)
	return git(t, dir, "rev-parse", "HEAD")
}

func TestMoveOntoAdvancedBase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	git(t, root, "init", "-q", "-b", "main")
	// restack.Move commits with the repository's own identity.
	git(t, root, "config", "user.name", "t")
	git(t, root, "config", "user.email", "t@example.com")
	git(t, root, "config", "commit.gpgsign", "false")
	start := commitFile(t, root, "base.txt")

	worktree := filepath.Join(t.TempDir(), "wt")
	git(t, root, "worktree", "add", "-q", "-b", "mill/solo", worktree, "main")
	head := commitFile(t, worktree, "task.txt")
	tip := commitFile(t, root, "advanced.txt")

	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.CreateTask(ctx, taskspec.Spec{ID: "solo", Title: "solo"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveBranch(ctx, store.Branch{TaskID: "solo", Name: "mill/solo", Base: "main",
		BaseSHA: start, StartSHA: start, HeadSHA: head, Worktree: worktree}); err != nil {
		t.Fatal(err)
	}
	task, err := s.GetTask(ctx, "solo")
	if err != nil {
		t.Fatal(err)
	}

	mr, err := Move(ctx, s, config.Config{BaseBranch: "main"}, project.PathsAt(root), task, nil)
	if err != nil {
		t.Fatal(err)
	}
	newHead := git(t, worktree, "rev-parse", "HEAD")
	if mr.Onto != "main" || mr.OntoSHA != tip || mr.NewStart != tip || mr.OldHead != head || mr.NewHead != newHead || mr.UpToDate {
		t.Errorf("result = %+v; want a move onto %s with head %s", mr, tip, newHead)
	}
	if parent := git(t, worktree, "rev-parse", "HEAD^"); parent != tip {
		t.Errorf("parent of the moved commit = %s, want %s", parent, tip)
	}
	for _, f := range []string{"task.txt", "advanced.txt"} {
		if _, err := os.Stat(filepath.Join(worktree, f)); err != nil {
			t.Errorf("after the move: %v", err)
		}
	}
	br, err := s.GetBranch(ctx, "solo")
	if err != nil {
		t.Fatal(err)
	}
	if br.StartSHA != tip || br.HeadSHA != newHead {
		t.Errorf("branch row = %+v; want start %s, head %s", br, tip, newHead)
	}
}
