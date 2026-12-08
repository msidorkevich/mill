package keeper

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
)

// TestKeepRepublishOntoBaseWhenParentMergedMeanwhile covers the keeper's re-publish running
// the publish parent check: the parent's review was merged after the keeper read it, so the
// child is pushed onto main and the parent is landed, never pushed into review/<parent>.
func TestKeepRepublishOntoBaseWhenParentMergedMeanwhile(t *testing.T) {
	t.Parallel()
	e := ksmSetup(t)
	ctx := context.Background()
	e.ksmPublish(t, taskID)
	e.ksmPublish(t, ksmChild)
	before := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(ksmChild))

	// The child has new work to re-publish.
	br, err := e.o.Store.GetBranch(ctx, ksmChild)
	if err != nil {
		t.Fatal(err)
	}
	head := writeCommit(t, br.Worktree, "c2.txt", "more\n", "more work on c")
	br.HeadSHA, br.GateSHA = head, head
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	// The forge merges the parent's review before the keeper pushes.
	e.ksmMerge(t, publish.ReviewRef(taskID), "main")

	o := e.o
	o.Claimer = store.NewClaimer("keep")
	if err := e.o.Store.ClaimTasks(ctx, o.Claimer, []string{ksmChild}); err != nil {
		t.Fatal(err)
	}
	res := &Result{}
	k := &keeper{Options: o, upstream: o.Cfg.Remote + "/" + o.Cfg.BaseBranch, res: res}
	if err := k.republish(ctx, ksmChild); err != nil {
		t.Fatalf("republish: %v\n%s", err, e.out)
	}

	if pt, _ := e.o.Store.GetTask(ctx, taskID); pt.Status != store.TaskLanded {
		t.Errorf("parent = %s, want landed\n%s", pt.Status, e.out)
	}
	if ct, _ := e.o.Store.GetTask(ctx, ksmChild); ct.Status != store.TaskPublished {
		t.Errorf("child = %s (%q), want published\n%s", ct.Status, ct.Reason, e.out)
	}
	after := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(ksmChild))
	if after == before {
		t.Fatalf("review/%s was not re-published\n%s", ksmChild, e.out)
	}
	main := git(t, e.bare, "rev-parse", "refs/heads/main")
	if got := git(t, e.bare, "rev-parse", after+"^"); got != main {
		parentReview := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID))
		t.Errorf("review/%s sits on %s, want the remote main %s (review/%s is %s)", ksmChild, got, main, taskID, parentReview)
	}
	if len(res.Republished) != 1 || res.Republished[0].TaskID != ksmChild {
		t.Errorf("republished = %+v, want %s", res.Republished, ksmChild)
	}
}
