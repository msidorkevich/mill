package keeper

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/syncer"
)

// sharedRestackNewWork rebases the child onto the remote main and gives it a further commit, as
// a restack onto main would, so that a re-publish has something to push.
func sharedRestackNewWork(t *testing.T, e *ksmEnv) {
	t.Helper()
	ctx := context.Background()
	git(t, e.root, "fetch", "-q", "origin")
	br, err := e.o.Store.GetBranch(ctx, ksmChild)
	if err != nil {
		t.Fatal(err)
	}
	tip := git(t, e.root, "rev-parse", "refs/remotes/origin/main")
	git(t, br.Worktree, "rebase", "-q", "--onto", tip, br.StartSHA)
	br.Base, br.BaseSHA, br.StartSHA = "main", tip, tip
	br.HeadSHA = writeCommit(t, br.Worktree, "c2.txt", "more\n", "more work on c")
	br.GateSHA = br.HeadSHA
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
}

// sharedRestackKeeper is a keeper over the env as Pass builds it, without landing the parent.
func sharedRestackKeeper(e *ksmEnv) (*keeper, *Result) {
	o := e.o
	o.Claimer = store.NewClaimer("keep")
	res := &Result{}
	return &keeper{Options: o, upstream: o.Cfg.Remote + "/" + o.Cfg.BaseBranch, res: res}, res
}

// The child's review was merged into main and then deleted: the keeper's re-publish finds the
// published commit on the base and marks the task landed, as the syncer does, instead of
// blocking it with the deleted-branch text.
func TestKeeperLandsTaskWhoseDeletedReviewBranchReachedBase(t *testing.T) {
	t.Parallel()
	e := ksmSetup(t)
	ctx := context.Background()
	e.ksmPublish(t, taskID)
	e.ksmPublish(t, ksmChild)
	e.ksmMerge(t, publish.ReviewRef(taskID), "main")
	e.ksmMerge(t, publish.ReviewRef(ksmChild), "main")
	git(t, e.forge, "push", "-q", "origin", ":"+publish.ReviewRef(ksmChild))
	sharedRestackNewWork(t, e)
	pushes := e.ksmPushLog(t)
	k, res := e.ksmKeeper(t)

	if err := k.claims().WithClaim(ctx, ksmChild, store.TaskPublished, func() error {
		return k.republishWith(ctx, ksmChild, true)
	}); err != nil {
		t.Fatalf("republish: %v\n%s", err, e.out)
	}

	tk, _ := e.o.Store.GetTask(ctx, ksmChild)
	if tk.Status != store.TaskLanded {
		t.Fatalf("child = %s (%q), want landed\n%s", tk.Status, tk.Reason, e.out)
	}
	if len(res.Sync.Landed) != 1 || res.Sync.Landed[0].TaskID != ksmChild || res.Sync.Landed[0].Method != syncer.MethodAncestor {
		t.Errorf("landed = %+v, want %s by %s", res.Sync.Landed, ksmChild, syncer.MethodAncestor)
	}
	if len(res.Blocked) != 0 || len(res.Republished) != 0 {
		t.Errorf("blocked = %+v, republished = %+v; want neither", res.Blocked, res.Republished)
	}
	if got := ksmRead(t, pushes); got != "" {
		t.Errorf("pushed to the remote:\n%s", got)
	}
}

// The remote cannot be reached, so the merged check of the keeper's re-publish cannot decide:
// as in the syncer, the task stays published and the error is returned (and ends the pass)
// instead of blocking the task.
func TestKeeperLeavesTaskPublishedWhenParentCheckCannotDecide(t *testing.T) {
	t.Parallel()
	e := ksmSetup(t)
	ctx := context.Background()
	e.ksmPublish(t, taskID)
	e.ksmPublish(t, ksmChild)
	before, err := e.o.Store.GetBranch(ctx, ksmChild)
	if err != nil {
		t.Fatal(err)
	}
	br := before
	br.HeadSHA = writeCommit(t, br.Worktree, "c2.txt", "more\n", "more work on c")
	br.GateSHA = br.HeadSHA
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	git(t, e.root, "remote", "set-url", "origin", e.bare+".gone")
	e.o.Sleep = func(context.Context, time.Duration) error { return nil }
	k, res := sharedRestackKeeper(e)

	err = k.claims().WithClaim(ctx, ksmChild, store.TaskPublished, func() error {
		return k.republish(ctx, ksmChild)
	})
	// The merged check fetches first: the failed fetch is the error, and it says what to do next.
	if err == nil || !strings.Contains(err.Error(), "fetch origin") || !strings.Contains(err.Error(), "the next pass retries") {
		t.Fatalf("republish = %v, want the failed fetch of origin and the next step\n%s", err, e.out)
	}
	tk, _ := e.o.Store.GetTask(ctx, ksmChild)
	if tk.Status != store.TaskPublished {
		t.Errorf("child = %s (%q), want published", tk.Status, tk.Reason)
	}
	if after, _ := e.o.Store.GetBranch(ctx, ksmChild); after.PublishedSHA != before.PublishedSHA {
		t.Errorf("published commit = %s, want it still %s", short(after.PublishedSHA), short(before.PublishedSHA))
	}
	if len(res.Blocked) != 0 || len(res.Republished) != 0 {
		t.Errorf("blocked = %+v, republished = %+v; want neither", res.Blocked, res.Republished)
	}
}

// A move of a task that landed meanwhile failed: the keeper skips it with the Gone outcome
// instead of blocking it; a task still there is blocked with the keeper's text.
func TestKeeperMoveFailedSkipsTaskThatLandedMeanwhile(t *testing.T) {
	t.Parallel()
	e := ksmSetup(t)
	ctx := context.Background()
	tk, err := e.o.Store.GetTask(ctx, ksmChild)
	if err != nil {
		t.Fatal(err)
	}
	br, err := e.o.Store.GetBranch(ctx, ksmChild)
	if err != nil {
		t.Fatal(err)
	}
	moveErr := errors.New("the resolver could not run")

	storetest.SetStatus(t, e.o.Store, ksmChild, store.TaskLanded)
	k, res := sharedRestackKeeper(e)
	err = k.ops().MoveFailed(ctx, tk, br, "moving", "main", br.BaseSHA, moveErr)
	var gone *claimwork.GoneError
	if !errors.As(err, &gone) || gone.TaskID != ksmChild {
		t.Fatalf("MoveFailed = %v, want a GoneError for %s", err, ksmChild)
	}
	if got, _ := e.o.Store.GetTask(ctx, ksmChild); got.Status != store.TaskLanded {
		t.Errorf("child = %s (%q), want landed", got.Status, got.Reason)
	}
	if len(res.Blocked) != 0 {
		t.Errorf("blocked = %+v, want nothing", res.Blocked)
	}
	if err := k.skipGone(ksmChild, err); err != nil {
		t.Errorf("skipGone = %v, want the task skipped", err)
	}

	// The same failure on a task still verified blocks it with the keeper's text.
	e = ksmSetup(t)
	if tk, err = e.o.Store.GetTask(ctx, ksmChild); err != nil {
		t.Fatal(err)
	}
	if br, err = e.o.Store.GetBranch(ctx, ksmChild); err != nil {
		t.Fatal(err)
	}
	k, res = sharedRestackKeeper(e)
	if err := k.ops().MoveFailed(ctx, tk, br, "moving", "main", br.BaseSHA, moveErr); err != nil {
		t.Fatalf("MoveFailed = %v, want nil", err)
	}
	want := "keeper: moving onto main (" + short(br.BaseSHA) + ") failed: the resolver could not run; the branch is unchanged; " + retryAdvice
	if got, _ := e.o.Store.GetTask(ctx, ksmChild); got.Status != store.TaskBlocked || got.Reason != want {
		t.Errorf("child = %s (%q), want blocked (%q)", got.Status, got.Reason, want)
	}
	if len(res.Blocked) != 1 || res.Blocked[0].Reason != want {
		t.Errorf("blocked = %+v", res.Blocked)
	}
}
