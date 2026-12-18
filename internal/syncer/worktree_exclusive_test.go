package syncer

import (
	"context"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// syncExclLockWait is a context that tells when a call made with it is about to take the
// worktree lock (gitx.LockWorktree) of one worktree: that lock looks up its own key in the
// context right before it waits, so the lookup is the moment the caller reaches the wait.
type syncExclLockWait struct {
	context.Context
	gitDir  string
	reached chan struct{}
	once    sync.Once
}

// syncExclLockWaitContext returns a context whose reached channel closes once a call made
// with it reaches the worktree lock of wt.
func syncExclLockWaitContext(t *testing.T, wt string) *syncExclLockWait {
	t.Helper()
	gitDir := git(t, wt, "rev-parse", "--absolute-git-dir")
	if resolved, err := filepath.EvalSymlinks(gitDir); err == nil {
		gitDir = resolved
	}
	return &syncExclLockWait{Context: context.Background(), gitDir: gitDir, reached: make(chan struct{})}
}

func (c *syncExclLockWait) Value(key any) any {
	if v := reflect.ValueOf(key); v.Kind() == reflect.String && v.Type().String() == "gitx.wtExclusiveKey" && v.String() == c.gitDir {
		c.once.Do(func() { close(c.reached) })
	}
	return c.Context.Value(key)
}

type syncExclOutcome struct {
	res Result
	err error
}

// syncExclSync runs Sync in the background and returns its outcome on a channel.
func syncExclSync(ctx context.Context, o Options) <-chan syncExclOutcome {
	ch := make(chan syncExclOutcome, 1)
	go func() {
		res, err := Sync(ctx, o)
		ch <- syncExclOutcome{res, err}
	}()
	return ch
}

// syncExclActivity reads the activity of the live claim on task id, or "" when it is not
// claimed. The test binary runs no mill command, so every claim's process counts as alive.
func syncExclActivity(t *testing.T, o Options, id string) string {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, o.Paths.DB, store.Options{ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	claims, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return claims[id].Activity
}

// The syncer restacks a task only while it holds the task's worktree: while another holder
// has it, the restack waits and leaves the branch alone, and it completes once the worktree
// is released.
func TestWorktreeExclusiveSyncRestackWaitsForHeldWorktree(t *testing.T) {
	t.Parallel()
	o := stackedGoal(t, true)
	ctx := context.Background()
	br, err := o.Store.GetBranch(ctx, "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	_, unlock, err := gitx.LockWorktree(ctx, br.Worktree)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	wait := syncExclLockWaitContext(t, br.Worktree)
	done := syncExclSync(wait, o)

	// The restack reached the wait for b's worktree, and cannot get past it while the test
	// holds the lock.
	testenv.Receive(t, "the wait of b's restack for its worktree", wait.reached)
	if got := syncExclActivity(t, o, "g1/b"); got != "sync: restack" {
		t.Fatalf("b waits for its worktree with activity %q, want its restack", got)
	}
	select {
	case out := <-done:
		t.Fatalf("Sync finished while the worktree was held: %+v, %v", out.res, out.err)
	default:
	}
	if head := git(t, br.Worktree, "rev-parse", "HEAD"); head != br.HeadSHA {
		t.Fatalf("b moved to %s while its worktree was held", head)
	}
	unlock()

	out := testenv.Receive(t, "the end of the sync after the worktree was released", done)
	if out.err != nil {
		t.Fatal(out.err)
	}
	if len(out.res.Restacked) != 1 || out.res.Restacked[0].TaskID != "g1/b" {
		t.Fatalf("restacked = %+v, want g1/b", out.res.Restacked)
	}
	if head := git(t, br.Worktree, "rev-parse", "HEAD"); head == br.HeadSHA || head != out.res.Restacked[0].NewHead {
		t.Fatalf("b is at %s, want the restacked head %s", head, out.res.Restacked[0].NewHead)
	}
}
