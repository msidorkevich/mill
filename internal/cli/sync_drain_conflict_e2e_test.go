//go:build e2e

package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// sarApprove queues the approval of task id at its latest attempt.
func sarApprove(t *testing.T, root, id string) {
	t.Helper()
	ctx := context.Background()
	s := openTestStore(t, root)
	n, err := s.MaxAttemptN(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveTask(ctx, id, n); err != nil {
		t.Fatal(err)
	}
}

func TestSyncResolvesBaseConflictOfApprovedTaskAndPublishesIt(t *testing.T) {
	t.Parallel()
	root, bare := sarConflict(t, `{`+sarResolve+`}`)
	sarApprove(t, root, "g1/a")
	r := run(t, root, nil, "sync")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Published from the queue: g1/a as review/g1/a at ") || strings.Contains(r.stdout, "Blocked:") {
		t.Fatalf("sync: %+v", r)
	}
	sarWantResolved(t, root, bare)
}

func TestSyncFailedResolutionBlocksApprovedTask(t *testing.T) {
	t.Parallel()
	root, bare := sarConflict(t, sarGiveUp)
	head := gitC(t, root, "rev-parse", "mill/g1/a")
	sarApprove(t, root, "g1/a")
	r := run(t, root, nil, "sync")
	if !strings.Contains(r.stdout, "Blocked:\n  g1/a  ") || !strings.Contains(r.stdout, "cannot reconcile a.txt") {
		t.Fatalf("sync: %+v", r)
	}
	sarWantBlocked(t, root, bare, head)
}

// The runner cannot be built, so a sync that built a pipeline would fail.
func TestSyncPublishesQueuedTaskWithoutConflictAndNeedsNoRunner(t *testing.T) {
	t.Parallel()
	root, _ := publishedGoal(t)
	sarNoRunner(t, root)
	sarApprove(t, root, "g1/a")
	r := run(t, root, nil, "sync")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Published from the queue: g1/a ") {
		t.Fatalf("sync: %+v", r)
	}
}

func TestSyncRestackWithoutConflictNeedsNoRunner(t *testing.T) {
	t.Parallel()
	root, _ := chainPublished(t, false)
	sarNoRunner(t, root)
	commitInWorktree(t, openTestStore(t, root), "g2/a", "more.txt", "m\n")
	r := run(t, root, nil, "sync")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Restacked:\n  g2/b  onto mill/g2/a ") {
		t.Fatalf("sync: %+v", r)
	}
}

func TestSyncRestackConflictWithoutRunnerFailsAndLeavesTask(t *testing.T) {
	t.Parallel()
	root, bare := chainPublished(t, true)
	sarNoRunner(t, root)
	syncResolveConflict(t, bare)
	head := gitC(t, root, "rev-parse", "mill/g2/b")
	r := run(t, root, nil, "sync")
	if r.code != ExitError || !strings.Contains(r.stderr, "g2/b: moving it onto ") || !strings.Contains(r.stderr, "missing.json") {
		t.Fatalf("sync: %+v", r)
	}
	if tk := sarTask(t, root, "g2/b"); tk.Status != store.TaskPublished {
		t.Errorf("g2/b = %s (%s), want still published", tk.Status, tk.Reason)
	}
	if got := gitC(t, root, "rev-parse", "mill/g2/b"); got != head {
		t.Errorf("mill/g2/b = %s, want unchanged %s", got, head)
	}
}
