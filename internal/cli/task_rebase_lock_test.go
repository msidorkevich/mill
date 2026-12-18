package cli

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// rcvLockWatchCtx is a context that closes reached the first time a gitx worktree lock
// looks up its key in it: LockWorktree does so right before it waits for the worktree. That
// is the observable signal that a command has reached the lock.
type rcvLockWatchCtx struct {
	context.Context
	once    sync.Once
	reached chan struct{}
}

func (c *rcvLockWatchCtx) Value(key any) any {
	if fmt.Sprintf("%T", key) == "gitx.wtExclusiveKey" {
		c.once.Do(func() { close(c.reached) })
	}
	return c.Context.Value(key)
}

// rebaseExclClaimed reports whether task id is claimed. The test binary runs no mill command,
// so every claim's process counts as alive.
func rebaseExclClaimed(t *testing.T, root, id string) bool {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, project.PathsAt(root).DB, store.Options{ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	claims, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, ok := claims[id]
	return ok
}

// `mill task rebase` moves the branch only while it holds the task's worktree: while another
// holder has it the command waits, and when its context ends it fails naming the worktree and
// leaves the branch unchanged.
func TestTaskRebaseWaitsForHeldWorktreeAndFailsWhenContextEnds(t *testing.T) {
	t.Parallel()
	root := soloRepo(t, `{"solo.txt": "s\n"}`)
	ctx := context.Background()
	s := openTestStore(t, root)
	br, err := s.GetBranch(ctx, "solo")
	if err != nil {
		t.Fatal(err)
	}
	commitOnMain(t, root, "m.txt", "m\n")
	_, unlock, err := gitx.LockWorktree(ctx, br.Worktree)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wctx := &rcvLockWatchCtx{Context: cctx, reached: make(chan struct{})}
	var out, errb bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- Run(wctx, Env{Stdout: &out, Stderr: &errb, Dir: root}, []string{"task", "rebase", "solo"})
	}()

	// The claim is taken before the worktree is locked: the rebase holds the task while it
	// waits.
	testenv.Eventually(t, "task rebase to claim the task", func() bool {
		select {
		case code := <-done:
			t.Fatalf("task rebase finished (%d) before claiming the task\nstdout: %s\nstderr: %s", code, out.String(), errb.String())
		default:
		}
		return rebaseExclClaimed(t, root, "solo")
	})
	testenv.Eventually(t, "task rebase to reach the worktree lock", func() bool {
		select {
		case <-wctx.reached:
			return true
		case code := <-done:
			t.Fatalf("task rebase finished (%d) before it reached the worktree lock\nstdout: %s\nstderr: %s", code, out.String(), errb.String())
		default:
		}
		return false
	})
	// The test holds the worktree until it ends, so the lock can only end in the context's
	// cancellation: the error below proves the rebase waited at the lock until then.
	cancel()

	code := testenv.Receive(t, "task rebase to return after its context ended", done)
	if code != ExitError || !strings.Contains(errb.String(), "lock worktree "+br.Worktree+": context canceled") {
		t.Fatalf("code = %d, want %d with an error naming the worktree %s and the cancelled wait\nstdout: %s\nstderr: %s", code, ExitError, br.Worktree, out.String(), errb.String())
	}
	if head := gitC(t, br.Worktree, "rev-parse", "HEAD"); head != br.HeadSHA {
		t.Fatalf("the branch moved to %s, want it unchanged at %s", head, br.HeadSHA)
	}
}
