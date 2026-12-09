package fanin

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func fancancelGit(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func fancancelMust(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := fancancelGit(t, dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return out
}

func fancancelCommit(t *testing.T, dir, file, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	fancancelMust(t, dir, "add", file)
	fancancelMust(t, dir, "commit", "-q", "-m", file+": "+content)
	return fancancelMust(t, dir, "rev-parse", "HEAD")
}

// TestFanInRestackCancelRestoresBranch cancels the restack's context from inside the
// conflict resolver of a dependency merge: the restore must still run, leaving the worktree
// on its branch at its old head with no merge in progress.
func TestFanInRestackCancelRestoresBranch(t *testing.T) {
	wt := t.TempDir()
	fancancelMust(t, wt, "init", "-q", "-b", "main")
	fancancelCommit(t, wt, "shared.txt", "base\n")

	fancancelMust(t, wt, "checkout", "-q", "-b", "mill/g1/deep", "main")
	deepHead := fancancelCommit(t, wt, "shared.txt", "deep\n")
	fancancelMust(t, wt, "checkout", "-q", "-b", "mill/g1/other", "main")
	otherHead := fancancelCommit(t, wt, "shared.txt", "other\n")

	fancancelMust(t, wt, "checkout", "-q", "-b", "mill/g1/c", "mill/g1/deep")
	taskHead := fancancelCommit(t, wt, "own.txt", "own\n")

	br := store.Branch{TaskID: "g1/c", Name: "mill/g1/c", Base: "mill/g1/deep", Worktree: wt,
		BaseSHA: deepHead, StartSHA: deepHead, HeadSHA: taskHead}
	tg := Target{
		Parents: []Parent{
			{ID: "g1/deep", Branch: "mill/g1/deep", Head: deepHead, Deepest: true},
			{ID: "g1/other", Branch: "mill/g1/other", Head: otherHead},
		},
		Onto: "mill/g1/deep", Base: "mill/g1/deep", BaseSHA: deepHead,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := false
	resolve := func(rctx context.Context, s Stop) error {
		stopped = true
		cancel() // the operator presses Ctrl-C while the merge waits on its conflicts
		return rctx.Err()
	}
	_, err := Restack(ctx, Options{Branch: br, Target: tg, Resolve: resolve})
	if !stopped {
		t.Fatal("the dependency merge did not stop on its conflict; the test setup is wrong")
	}
	if err == nil {
		t.Fatal("Restack succeeded after its context was cancelled")
	}
	if strings.Contains(err.Error(), "could not be restored") {
		t.Fatalf("the restore failed: %v", err)
	}

	if out, err := fancancelGit(t, wt, "rev-parse", "-q", "--verify", "MERGE_HEAD"); err == nil {
		t.Errorf("a merge is still in progress: MERGE_HEAD = %s", out)
	}
	if got := fancancelMust(t, wt, "symbolic-ref", "-q", "--short", "HEAD"); got != br.Name {
		t.Errorf("worktree is on %q; want %q", got, br.Name)
	}
	if got := fancancelMust(t, wt, "rev-parse", "HEAD"); got != taskHead {
		t.Errorf("HEAD = %s; want the old head %s", got, taskHead)
	}
	if got := fancancelMust(t, wt, "status", "--porcelain"); got != "" {
		t.Errorf("worktree is not clean:\n%s", got)
	}
}
