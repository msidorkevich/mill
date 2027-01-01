package claimwork

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

// TestMain keeps every git the tests start from running background maintenance.
func TestMain(m *testing.M) {
	if err := testenv.DisableGitMaintenance(); err != nil {
		panic(err)
	}
	if err := testenv.DisableLoadWait(); err != nil {
		panic(err)
	}
	storetest.UseTemplate()
	os.Exit(m.Run())
}

// gitRepo makes a temporary git repository on branch main with one commit.
func gitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

// tempStore opens a temporary store holding the tasks ids. Every claim counts as alive.
func tempStore(t *testing.T, ids ...string) *store.Store {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{
		ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	for _, id := range ids {
		sp := taskspec.Spec{ID: id, Title: "Title " + id, Kind: "implement", Spec: "do it",
			Acceptance: []string{"works"}, Checks: []string{"go test ./..."}, Owns: []string{"a.go"}, Size: "M"}
		if err := s.CreateTask(ctx, sp); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestLockWorktreeWithCancelledContextReturnsContextErrorWithoutRunningBody(t *testing.T) {
	t.Parallel()
	wt := gitRepo(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ran := false
	err := LockWorktree(ctx, wt, "main", func(context.Context) error { ran = true; return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("LockWorktree = %v; want context.Canceled", err)
	}
	if ran {
		t.Fatal("the body ran with a cancelled context")
	}
}

func TestLockWorktreeCancelledWhileHeldReturnsContextErrorWithoutRunningBody(t *testing.T) {
	t.Parallel()
	wt := gitRepo(t)
	_, unlock, err := gitx.LockWorktree(context.Background(), wt)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	ran := make(chan struct{}, 1)
	go func() {
		done <- LockWorktree(ctx, wt, "main", func(context.Context) error { ran <- struct{}{}; return nil })
	}()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("LockWorktree = %v; want context.Canceled", err)
	}
	select {
	case <-ran:
		t.Fatal("the body ran while another holder had the worktree")
	default:
	}
}

func TestLockWorktreeRunsBodyOnHeldWorktree(t *testing.T) {
	t.Parallel()
	wt := gitRepo(t)
	ran := false
	err := LockWorktree(context.Background(), wt, "main", func(lctx context.Context) error {
		ran = true
		// The body's context holds the lock: a nested lock re-enters it.
		_, unlock, err := gitx.LockWorktree(lctx, wt)
		if err != nil {
			return err
		}
		unlock()
		return nil
	})
	if err != nil || !ran {
		t.Fatalf("LockWorktree = %v, body ran %v; want nil, true", err, ran)
	}
}

func TestLockWorktreeRunsBodyUnlockedWhenNotACheckout(t *testing.T) {
	t.Parallel()
	ran := false
	err := LockWorktree(context.Background(), t.TempDir(), "main", func(context.Context) error { ran = true; return nil })
	if err != nil || !ran {
		t.Fatalf("LockWorktree = %v, body ran %v; want nil, true so that the caller's check reports it", err, ran)
	}
}

func TestWithClaimReleasesClaimWhenFnFails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tempStore(t, "g1/a")
	task, err := s.GetTask(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	w := &Worker{Store: s, Claimer: store.NewClaimer("sync")}
	boom := errors.New("boom")
	ran := false
	err = w.WithClaim(ctx, "g1/a", task.Status, func() error {
		ran = true
		claims, err := s.ClaimedTasks(ctx)
		if err != nil {
			return err
		}
		if _, ok := claims["g1/a"]; !ok {
			t.Error("fn ran without the task claimed")
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("WithClaim = %v; want fn's error", err)
	}
	if !ran {
		t.Fatal("fn did not run")
	}
	claims, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := claims["g1/a"]; ok {
		t.Fatalf("the claim was kept after fn failed: %+v", c)
	}
}

func TestWithClaimLeavesBusyTaskAndReportsIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tempStore(t, "g1/a")
	task, err := s.GetTask(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	other := store.Claimer{Owner: "other", PID: 1, Command: "run", Executable: "mill"}
	if err := s.ClaimTasks(ctx, other, []string{"g1/a"}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	var busy []string
	w := &Worker{Store: s, Claimer: store.NewClaimer("sync"), Out: &out,
		OnBusy: func(id, doing string) { busy = append(busy, id) }}
	if err := w.WithClaim(ctx, "g1/a", task.Status, func() error { t.Error("fn ran on a busy task"); return nil }); err != nil {
		t.Fatalf("WithClaim = %v; want nil", err)
	}
	if len(busy) != 1 || busy[0] != "g1/a" {
		t.Fatalf("busy = %v; want [g1/a]", busy)
	}
	if !strings.Contains(out.String(), "g1/a: busy") {
		t.Fatalf("output %q; want it to say g1/a is busy", out.String())
	}
}

func TestBlockPublishBlocksApprovedTaskAndReportsIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tempStore(t, "g1/a")
	storetest.SetStatus(t, s, "g1/a", store.TaskVerified)
	if err := s.ApproveTask(ctx, "g1/a", 2); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	var blocked []string
	w := &Worker{Store: s, Out: &out, OnBlocked: func(id, reason string) { blocked = append(blocked, id+": "+reason) }}
	if err := w.BlockPublish(ctx, "g1/a", 2, "push failed"); err != nil {
		t.Fatal(err)
	}
	tk, err := s.GetTask(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked || tk.PublishBlocked != 2 || tk.Reason != "push failed" || !tk.Approved {
		t.Errorf("task = %+v, want an approved publish block of attempt 2", tk)
	}
	if len(blocked) != 1 || blocked[0] != "g1/a: push failed" || out.String() != "g1/a: blocked: push failed\n" {
		t.Errorf("OnBlocked got %q, log %q; want the block reported once in each", blocked, out.String())
	}
}

func TestBlockPublishLeavesLandedTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tempStore(t, "g1/a")
	storetest.SetStatus(t, s, "g1/a", store.TaskLanded)
	w := &Worker{Store: s, OnBlocked: func(id, _ string) { t.Errorf("OnBlocked called for %s", id) }}
	var gone *GoneError
	if err := w.BlockPublish(ctx, "g1/a", 1, "push failed"); !errors.As(err, &gone) || gone.Status != store.TaskLanded {
		t.Errorf("BlockPublish = %v, want a GoneError of a landed task", err)
	}
}

// preflightGit runs git in dir with a test identity and returns its trimmed output.
func preflightGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestPreflightBlockNamesHandAddedCommitAndHowToKeepOrDropIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := gitRepo(t)
	s := tempStore(t, "g1/a")
	recorded := preflightGit(t, repo, "rev-parse", "HEAD")
	preflightGit(t, repo, "commit", "-q", "--allow-empty", "-m", "fix typo by hand")
	added := preflightGit(t, repo, "rev-parse", "HEAD")
	preflightGit(t, repo, "commit", "-q", "--allow-empty", "-m", "second hand commit")
	if err := s.SaveBranch(ctx, store.Branch{TaskID: "g1/a", Name: "main", Worktree: repo, StartSHA: recorded, BaseSHA: recorded, HeadSHA: recorded}); err != nil {
		t.Fatal(err)
	}
	task, err := s.GetTask(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	br, err := s.GetBranch(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	w := &Worker{Store: s, Claimer: store.NewClaimer("sync"), Who: "sync", Verb: "restacked"}

	ok, err := w.Preflight(ctx, task, br, "main")
	if err != nil || ok {
		t.Fatalf("Preflight = %v, %v; want a block", ok, err)
	}
	got, err := s.GetTask(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.TaskBlocked {
		t.Fatalf("status = %s, want blocked", got.Status)
	}
	for _, want := range []string{
		"probably added by hand",
		strx.Short(added) + ` "fix typo by hand" and 1 more commit`,
		"head mill recorded (" + strx.Short(recorded) + ")",
		"To keep them, run `mill task retry g1/a`",
		"to drop them, run `git -C " + repo + " reset --hard " + strx.Short(recorded) + "`, then `mill task rebase g1/a`",
	} {
		if !strings.Contains(got.Reason, want) {
			t.Errorf("reason = %q\nwant it to contain %q", got.Reason, want)
		}
	}
	if strings.Contains(got.Reason, "mill review") {
		t.Errorf("reason = %q names `mill review changes`, which refuses a blocked task", got.Reason)
	}
}
