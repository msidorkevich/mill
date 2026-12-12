package gitx

import (
	"context"
	"path/filepath"
	"testing"
)

func TestRebaseInProgressDetectsStoppedRebase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir, base, main, _ := divergedRepo(t, true)
	if in, err := RebaseInProgress(ctx, dir); err != nil || in {
		t.Fatalf("before the rebase: in progress = %v, %v; want false", in, err)
	}
	st, err := RebaseStart(ctx, dir, main, base, false)
	if err != nil {
		t.Fatal(err)
	}
	if st.Done {
		t.Fatalf("state = %+v, want the rebase stopped on its conflict", st)
	}
	if in, err := RebaseInProgress(ctx, dir); err != nil || !in {
		t.Fatalf("stopped rebase: in progress = %v, %v; want true", in, err)
	}
	if err := RebaseAbort(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if in, err := RebaseInProgress(ctx, dir); err != nil || in {
		t.Fatalf("after the abort: in progress = %v, %v; want false", in, err)
	}
}

func TestGitPathExistsReportsMissingPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := repo(t)
	// A linked worktree resolves git-dir paths to its own git dir, outside dir.
	wt := filepath.Join(t.TempDir(), "wt")
	mustRun(t, ctx, dir, "worktree", "add", "-q", "-b", "side", wt)
	for _, d := range []string{dir, wt} {
		if ok, err := GitPathExists(ctx, d, "MERGE_HEAD"); err != nil || ok {
			t.Errorf("%s: MERGE_HEAD exists = %v, %v; want false, nil", d, ok, err)
		}
		if ok, err := GitPathExists(ctx, d, "HEAD"); err != nil || !ok {
			t.Errorf("%s: HEAD exists = %v, %v; want true, nil", d, ok, err)
		}
	}
	// Outside a repository the check cannot decide, so it fails instead of reporting false.
	if ok, err := GitPathExists(ctx, t.TempDir(), "MERGE_HEAD"); err == nil {
		t.Errorf("outside a repository: exists = %v with no error; want an error", ok)
	}
}
