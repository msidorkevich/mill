package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// hooksOffInstall writes each named hook into the repository r (shared by its worktrees); each
// hook creates <markers>/<name> when it runs. It returns the markers directory.
func hooksOffInstall(t *testing.T, r string, names ...string) string {
	t.Helper()
	markers := t.TempDir()
	for _, name := range names {
		script := "#!/bin/sh\ntouch " + testenv.Quote(filepath.Join(markers, name)) + "\n"
		testenv.WriteExecutable(t, filepath.Join(r, ".git", "hooks", name), []byte(script))
	}
	return markers
}

// hooksOffRan reports whether the hook name left its marker in markers.
func hooksOffRan(t *testing.T, markers, name string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(markers, name))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

func TestHooksDoNotRunForCommitMergeAndCheckoutInWorktree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := repo(t)
	mustRun(t, ctx, r, "branch", "side")
	side := filepath.Join(t.TempDir(), "side")
	if err := AddWorktreeForBranch(ctx, r, side, "side"); err != nil {
		t.Fatal(err)
	}
	commitFile(t, side, "side.txt", "side\n", "side")
	base, err := RevParse(ctx, r, "main")
	if err != nil {
		t.Fatal(err)
	}
	markers := hooksOffInstall(t, r, "post-commit", "post-merge", "post-checkout")

	// The hooks are live: a plain git checkout in a worktree runs post-checkout.
	wt := filepath.Join(t.TempDir(), "wt")
	if err := AddWorktree(ctx, r, wt, "mill/g1/a", base); err != nil {
		t.Fatal(err)
	}
	plain := exec.Command(Bin(), "checkout", "-q", "-b", "plain")
	plain.Dir = wt
	if out, err := plain.CombinedOutput(); err != nil {
		t.Fatalf("plain git checkout: %v: %s", err, out)
	}
	if !hooksOffRan(t, markers, "post-checkout") {
		t.Fatal("post-checkout did not run for a plain git checkout; the test cannot tell anything")
	}
	if err := os.Remove(filepath.Join(markers, "post-checkout")); err != nil {
		t.Fatal(err)
	}

	// mill's checkout, commit and merge in the worktree run none of them.
	mustRun(t, ctx, wt, "checkout", "-q", "mill/g1/a")
	commitFile(t, wt, "a.txt", "a\n", "a")
	if err := Merge(ctx, wt, "side", "merge side"); err != nil {
		t.Fatal(err)
	}
	wt2 := filepath.Join(t.TempDir(), "wt2")
	if err := AddWorktree(ctx, r, wt2, "mill/g1/b", base); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"post-commit", "post-merge", "post-checkout"} {
		if hooksOffRan(t, markers, name) {
			t.Errorf("%s hook ran for mill's git command in a worktree", name)
		}
	}
}

func TestHooksPrePushStillRunsForPush(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := repo(t)
	bareRemote(t, r)
	markers := hooksOffInstall(t, r, "pre-push")
	head, err := RevParse(ctx, r, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := PushReview(ctx, r, "origin", head, "review/g1/a", ""); err != nil {
		t.Fatal(err)
	}
	if !hooksOffRan(t, markers, "pre-push") {
		t.Fatal("pre-push hook did not run for PushReview")
	}
}
