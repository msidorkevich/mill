package syncer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// rpcSetup publishes task p of the stacked goal, then moves the base branch so that p conflicts
// with it. It returns the env and p's task.
func rpcSetup(t *testing.T) (*restackOpsEnv, store.Task) {
	t.Helper()
	e := restackOpsSetup(t)
	p := e.ids["p"]
	e.smPublish(t, "p")
	root := e.o.Paths.Root
	if err := os.WriteFile(filepath.Join(root, "p.txt"), []byte("other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", "p.txt")
	git(t, root, "commit", "-q", "-m", "other")
	git(t, root, "push", "-q", "origin", "HEAD:main")
	tk, _ := e.restackOpsTask(t, p)
	return e, tk
}

// rpcMove puts task p on the base's new tip with a resolved commit, as a resolver would.
func rpcMove(t *testing.T, e *restackOpsEnv) {
	t.Helper()
	ctx := context.Background()
	_, br := e.restackOpsTask(t, e.ids["p"])
	git(t, br.Worktree, "reset", "-q", "--hard", "origin/main")
	if err := os.WriteFile(filepath.Join(br.Worktree, "p.txt"), []byte("resolved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, br.Worktree, "add", "p.txt")
	git(t, br.Worktree, "commit", "-q", "-m", "resolved")
	head := git(t, br.Worktree, "rev-parse", "HEAD")
	base := git(t, br.Worktree, "rev-parse", "origin/main")
	br.BaseSHA, br.StartSHA, br.HeadSHA, br.GateSHA = base, base, head, head
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
}

func TestRepublishConflictLeavesTaskAloneWhenHookDidNotMoveIt(t *testing.T) {
	t.Parallel()
	e, tk := rpcSetup(t)
	calls := 0
	rp := Republishing{Activity: "push", Failed: "re-publishing failed",
		OnConflict: func(ctx context.Context, got store.Task) (bool, error) {
			calls++
			return false, nil
		}}

	if err := e.ops.Republish(context.Background(), tk, rp); err != nil {
		t.Fatalf("Republish = %v, want nil", err)
	}
	got, _ := e.restackOpsTask(t, tk.ID)
	if calls != 1 || got.Status != store.TaskPublished || len(e.blocked) != 0 {
		t.Errorf("calls %d, %s = %s, blocked %v; want 1 call, published, nothing blocked", calls, tk.ID, got.Status, e.blocked)
	}
}

func TestRepublishConflictPublishesAgainAfterHookMovedTask(t *testing.T) {
	t.Parallel()
	e, tk := rpcSetup(t)
	_, before := e.restackOpsTask(t, tk.ID)
	calls := 0
	rp := Republishing{Activity: "push", Failed: "re-publishing failed",
		OnConflict: func(ctx context.Context, got store.Task) (bool, error) {
			calls++
			rpcMove(t, e)
			return true, nil
		}}

	if err := e.ops.Republish(context.Background(), tk, rp); err != nil {
		t.Fatalf("Republish = %v, want nil", err)
	}
	got, br := e.restackOpsTask(t, tk.ID)
	if calls != 1 || !store.IsPublished(got.Status) || len(e.blocked) != 0 {
		t.Fatalf("calls %d, %s = %s, blocked %v; want 1 call, published, nothing blocked", calls, tk.ID, got.Status, e.blocked)
	}
	if br.PublishedSHA == "" || br.PublishedSHA == before.PublishedSHA || br.HeadSHA == before.HeadSHA {
		t.Errorf("published commit %s (was %s), head %s (was %s); want a new publish of the new head", br.PublishedSHA, before.PublishedSHA, br.HeadSHA, before.HeadSHA)
	}
	if len(e.republished) != 1 || e.republished[0].SHA != br.PublishedSHA || e.republished[0].Ref == "" {
		t.Errorf("republished = %+v, want one with the new SHA %s and a ref", e.republished, br.PublishedSHA)
	}
}

func TestRepublishConflictBlocksOnSecondFailureWithoutSecondHookCall(t *testing.T) {
	t.Parallel()
	e, tk := rpcSetup(t)
	calls := 0
	rp := Republishing{Activity: "push", Failed: "re-publishing failed",
		// The task is "moved" without resolving anything: the second publish conflicts again.
		OnConflict: func(ctx context.Context, got store.Task) (bool, error) {
			calls++
			return true, nil
		}}

	if err := e.ops.Republish(context.Background(), tk, rp); err != nil {
		t.Fatalf("Republish = %v, want nil", err)
	}
	got, _ := e.restackOpsTask(t, tk.ID)
	if calls != 1 || got.Status != store.TaskBlocked || !strings.HasPrefix(got.Reason, "tester: re-publishing failed: ") {
		t.Errorf("calls %d, %s = %s (%q); want 1 call, blocked with the prefixed reason", calls, tk.ID, got.Status, got.Reason)
	}
}

func TestRepublishConflictReturnsHookErrorJoinedWithRefusal(t *testing.T) {
	t.Parallel()
	e, tk := rpcSetup(t)
	rp := Republishing{Activity: "push", Failed: "re-publishing failed",
		OnConflict: func(ctx context.Context, got store.Task) (bool, error) {
			return false, errors.New("resolver exploded")
		}}

	err := e.ops.Republish(context.Background(), tk, rp)
	if err == nil || !strings.Contains(err.Error(), "resolver exploded") || !strings.Contains(err.Error(), "conflicts") {
		t.Fatalf("Republish = %v, want the hook error joined with the refusal", err)
	}
	if got, _ := e.restackOpsTask(t, tk.ID); got.Status != store.TaskPublished {
		t.Errorf("%s = %s, want published", tk.ID, got.Status)
	}
}

func TestRepublishConflictBlocksTaskWithoutHook(t *testing.T) {
	t.Parallel()
	e, tk := rpcSetup(t)

	if err := e.ops.Republish(context.Background(), tk, Republishing{Activity: "push", Failed: "re-publishing failed"}); err != nil {
		t.Fatalf("Republish = %v, want nil", err)
	}
	got, _ := e.restackOpsTask(t, tk.ID)
	if got.Status != store.TaskBlocked || !strings.HasPrefix(got.Reason, "tester: re-publishing failed: ") || !strings.Contains(got.Reason, "conflicts with") {
		t.Errorf("%s = %s (%q), want blocked by the conflict refusal", tk.ID, got.Status, got.Reason)
	}
}
