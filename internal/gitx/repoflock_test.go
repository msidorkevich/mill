package gitx

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// flockTCloneEnv names the clone the helper process fetches and pushes from; flockTNameEnv
// names the helper, which makes its review branch distinct.
const (
	flockTCloneEnv = "MILL_GITX_FLOCK_CLONE"
	flockTNameEnv  = "MILL_GITX_FLOCK_NAME"
	flockTRounds   = 30
	// flockTDone is printed by the helper once all its rounds succeeded.
	flockTDone = "flock-helper-done"
)

// flockTHelperMain is the helper process: it fetches and pushes in a loop and returns the
// exit code.
func flockTHelperMain() int {
	clone, name := os.Getenv(flockTCloneEnv), os.Getenv(flockTNameEnv)
	if err := flockTCycle(context.Background(), clone, name, flockTRounds); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println(flockTDone)
	return 0
}

// flockTCycle fetches origin and pushes a new commit to review/<name>, rounds times.
func flockTCycle(ctx context.Context, clone, name string, rounds int) error {
	branch := ReviewPrefix + name
	tree, err := TreeOf(ctx, clone, "main")
	if err != nil {
		return err
	}
	parent, err := RevParse(ctx, clone, "main")
	if err != nil {
		return err
	}
	expected := ""
	for i := range rounds {
		if err := Fetch(ctx, clone, "origin"); err != nil {
			return fmt.Errorf("round %d: fetch: %w", i, err)
		}
		sha, err := CommitTree(ctx, clone, tree, parent, fmt.Sprintf("%s round %d", name, i))
		if err != nil {
			return fmt.Errorf("round %d: commit-tree: %w", i, err)
		}
		if err := PushReview(ctx, clone, "origin", sha, branch, expected); err != nil {
			return fmt.Errorf("round %d: push: %w", i, err)
		}
		parent, expected = sha, sha
	}
	return nil
}

// flockTLockPath returns the git lock file of repo.
func flockTLockPath(t *testing.T, repo string) string {
	t.Helper()
	dir, err := CommonDir(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, gitLockFile)
}

// flockTHold takes the git lock of repo on a separate descriptor and returns its release.
func flockTHold(t *testing.T, repo string) func() {
	t.Helper()
	f, err := os.OpenFile(flockTLockPath(t, repo), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		t.Fatal(err)
	}
	return func() {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
			t.Error(err)
		}
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	}
}

func TestConcurrentProcessesFetchAndPushWithoutLockError(t *testing.T) {
	t.Parallel()
	r := repo(t)
	bare := bareRemote(t, r)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx := testenv.HangContext(t)
	names := []string{"flock-a", "flock-b"}
	cmds := make([]*exec.Cmd, len(names))
	outs := make([]*strings.Builder, len(names))
	for i, name := range names {
		cmd := exec.CommandContext(ctx, exe, "-test.run=^$")
		cmd.Env = append(os.Environ(), flockTCloneEnv+"="+r, flockTNameEnv+"="+name)
		outs[i] = &strings.Builder{}
		cmd.Stdout, cmd.Stderr = outs[i], outs[i]
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds[i] = cmd
	}
	for i, cmd := range cmds {
		err := cmd.Wait()
		out := outs[i].String()
		if err != nil {
			t.Errorf("helper %s: %v\n%s", names[i], err, out)
		} else if !strings.Contains(out, flockTDone) {
			t.Errorf("helper %s did no work (no %q in its output):\n%s", names[i], flockTDone, out)
		}
		if strings.Contains(out, "cannot lock ref") {
			t.Errorf("helper %s hit a ref lock error:\n%s", names[i], out)
		}
	}
	// Both helpers pushed all their rounds to the shared remote.
	for _, name := range names {
		n := mustRun(t, context.Background(), bare, "rev-list", "--count", "main.."+ReviewPrefix+name)
		if n != fmt.Sprint(flockTRounds) {
			t.Errorf("remote %s%s has %s commits past main, want %d", ReviewPrefix, name, n, flockTRounds)
		}
	}
}

// Not parallel: it changes gitLockTimeout, which parallel tests read.
func TestGitLockTimesOutWhileHeld(t *testing.T) {
	r := repo(t)
	bareRemote(t, r)
	old := gitLockTimeout
	gitLockTimeout = 5 * time.Millisecond
	defer func() { gitLockTimeout = old }()

	ctx := testenv.HangContext(t)
	release := flockTHold(t, r)
	err := Fetch(ctx, r, "origin")
	if err == nil {
		release()
		t.Fatal("fetch ran while another descriptor holds the git lock")
	}
	if lockPath := flockTLockPath(t, r); !strings.Contains(err.Error(), lockPath) {
		t.Errorf("error %q does not name the lock file %s", err, lockPath)
	}
	if !strings.Contains(err.Error(), "another mill process may be stuck in git fetch/push") {
		t.Errorf("error %q does not name the likely cause", err)
	}
	sha := mustRun(t, context.Background(), r, "rev-parse", "main")
	if err := PushReview(ctx, r, "origin", sha, "review/held", ""); err == nil || !strings.Contains(err.Error(), gitLockFile) {
		t.Errorf("push while the git lock is held: %v, want an error naming %s", err, gitLockFile)
	}

	// Once released, fetch and push take the lock again: the failure left no mutex held.
	gitLockTimeout = old
	release()
	if err := Fetch(ctx, r, "origin"); err != nil {
		t.Fatal(err)
	}
	if err := PushReview(ctx, r, "origin", sha, "review/held", ""); err != nil {
		t.Fatal(err)
	}
}

func TestGitLockWaitStopsOnContextCancel(t *testing.T) {
	t.Parallel()
	r := repo(t)
	lockPath := flockTLockPath(t, r)
	release := flockTHold(t, r)
	defer release()

	requireLockWait(t, lockPath, func(ctx context.Context) error {
		// No timeout: only the cancellation ends the wait.
		f, err := flockGit(ctx, lockPath, time.Millisecond, 0)
		if err == nil {
			f.Close()
		}
		return err
	})
}

func TestFetchWaitsForWorktreeAdministration(t *testing.T) {
	t.Parallel()
	r := repo(t)
	bareRemote(t, r)
	ctx := testenv.HangContext(t)
	// A `git worktree add` in progress writes worktrees/<name>/HEAD, which a fetch reads.
	unlock, err := lockWorktreeAdmin(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	adminLock := filepath.Join(filepath.Dir(flockTLockPath(t, r)), worktreeLockFile)
	waitCtx, waiting := withLockWait(ctx)
	done := make(chan error, 1)
	go func() { done <- Fetch(waitCtx, r, "origin") }()
	select {
	case path := <-waiting:
		if path != adminLock {
			t.Fatalf("fetch waits for the lock %s, want the worktree lock %s", path, adminLock)
		}
	case err := <-done:
		t.Fatalf("fetch ended (%v) while a worktree was being added, without waiting for %s", err, adminLock)
	}
	// The fetch is blocked on the worktree lock; it finishes only once the lock is released.
	unlock()
	if err := testenv.Receive(t, "the fetch to end", done); err != nil {
		t.Fatal(err)
	}
}
