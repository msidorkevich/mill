package syncer

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// restackOpsEnv is the stacked goal of smSetup with RestackOps whose texts no caller uses, and
// what they reported.
type restackOpsEnv struct {
	*smEnv
	ops         RestackOps
	blocked     []Blocked
	landed      []Landed
	republished []Republished
}

func restackOpsSetup(t *testing.T) *restackOpsEnv {
	t.Helper()
	e := &restackOpsEnv{smEnv: smSetup(t)}
	// As the keeper's claims: the publish checks the parent with the sync's landing detection.
	w := &claimwork.Worker{Store: e.o.Store, Out: e.out, Cfg: e.o.Cfg, Paths: e.o.Paths,
		LandParent: LandParent(e.o), DetectLanding: DetectLanding(e.o),
		OnBlocked: func(id, reason string) { e.blocked = append(e.blocked, Blocked{TaskID: id, Reason: reason}) }}
	e.ops = RestackOps{Store: e.o.Store, Worker: w, Cfg: e.o.Cfg, Paths: e.o.Paths,
		Prefix: "tester:", MoveAdvice: "; try again later",
		LandPublished: LandPublished(e.o, func(l Landed) { e.landed = append(e.landed, l) }),
		OnRepublished: func(rp Republished) { e.republished = append(e.republished, rp) }}
	return e
}

// restackOpsTask reads task id and its branch.
func (e *restackOpsEnv) restackOpsTask(t *testing.T, id string) (store.Task, store.Branch) {
	t.Helper()
	ctx := context.Background()
	tk, err := e.o.Store.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	br, err := e.o.Store.GetBranch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return tk, br
}

func TestRestackOpsMoveFailedReturnsGoneBeforeUnchangedCheck(t *testing.T) {
	t.Parallel()
	e := restackOpsSetup(t)
	c := e.ids["c"]
	tk, br := e.restackOpsTask(t, c)
	// Landed by another step after it was read; its branch is clean at its head.
	storetest.SetStatus(t, e.o.Store, c, store.TaskLanded)

	err := e.ops.MoveFailed(context.Background(), tk, br, "moving", "main", br.BaseSHA, errors.New("the resolver could not run"))
	var gone *claimwork.GoneError
	if !errors.As(err, &gone) || gone.TaskID != c {
		t.Fatalf("MoveFailed = %v, want a GoneError for %s", err, c)
	}
	if got, _ := e.restackOpsTask(t, c); got.Status != store.TaskLanded {
		t.Errorf("%s = %s (%q), want landed", c, got.Status, got.Reason)
	}
	if len(e.blocked) != 0 {
		t.Errorf("blocked %v, want nothing", e.blocked)
	}
}

func TestRestackOpsMoveFailedBlocksUnchangedBranchWithCallerTexts(t *testing.T) {
	t.Parallel()
	e := restackOpsSetup(t)
	c := e.ids["c"]
	tk, br := e.restackOpsTask(t, c)

	err := e.ops.MoveFailed(context.Background(), tk, br, "moving", "main", br.BaseSHA, errors.New("the resolver could not run"))
	if err != nil {
		t.Fatalf("MoveFailed = %v, want nil", err)
	}
	got, _ := e.restackOpsTask(t, c)
	want := "tester: moving onto main (" + short(br.BaseSHA) + ") failed: the resolver could not run; the branch is unchanged; try again later"
	if got.Status != store.TaskBlocked || got.Reason != want || got.RestackBlockedFrom != store.TaskVerified {
		t.Errorf("%s = %s (%q, from %q), want blocked (%q, from verified)", c, got.Status, got.Reason, got.RestackBlockedFrom, want)
	}
}

func TestRestackOpsRestoreStatusGivesRestackBlockedTaskItsStatusBack(t *testing.T) {
	t.Parallel()
	e := restackOpsSetup(t)
	ctx := context.Background()
	c := e.ids["c"]
	tk, _ := e.restackOpsTask(t, c)
	if err := e.ops.Worker.BlockRestack(ctx, tk, "conflict"); err != nil {
		t.Fatal(err)
	}
	tk, _ = e.restackOpsTask(t, c)

	tk, restored, err := e.ops.RestoreStatus(ctx, tk)
	if err != nil || !restored || tk.Status != store.TaskVerified {
		t.Fatalf("RestoreStatus = %s, %v, %v; want verified, true, nil", tk.Status, restored, err)
	}
	if got, _ := e.restackOpsTask(t, c); got.Status != store.TaskVerified || got.RestackBlockedFrom != "" {
		t.Errorf("%s = %s (from %q), want verified", c, got.Status, got.RestackBlockedFrom)
	}
	if want := c + ": restack succeeded; verified again"; !strings.Contains(e.out.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, e.out.String())
	}
	if _, restored, err := e.ops.RestoreStatus(ctx, tk); err != nil || restored {
		t.Errorf("RestoreStatus of a verified task = %v, %v; want false, nil", restored, err)
	}
}

func TestRestackOpsRepublishLeavesTaskPublishedOnParentCheckError(t *testing.T) {
	t.Parallel()
	e := restackOpsSetup(t)
	ctx := context.Background()
	c := e.ids["c"]
	e.smPublish(t, "p")
	e.smPublish(t, "c")
	tk, before := e.restackOpsTask(t, c)
	// The remote cannot be reached: the parent check cannot decide.
	gone := e.bare + ".gone"
	git(t, e.o.Paths.Root, "remote", "set-url", "origin", gone)

	err := e.ops.Republish(ctx, tk, Republishing{Activity: "push", Failed: "re-publishing failed"})
	var ce *publish.ParentCheckError
	if !errors.As(err, &ce) {
		t.Fatalf("Republish = %v, want a ParentCheckError", err)
	}
	got, after := e.restackOpsTask(t, c)
	if got.Status != store.TaskPublished {
		t.Errorf("%s = %s (%q), want published", c, got.Status, got.Reason)
	}
	if after.PublishedSHA != before.PublishedSHA {
		t.Errorf("published commit = %s, want it still %s", short(after.PublishedSHA), short(before.PublishedSHA))
	}
	if len(e.blocked) != 0 || len(e.republished) != 0 {
		t.Errorf("blocked %v, republished %v; want neither", e.blocked, e.republished)
	}
}

func TestRestackOpsDeletedReviewBranchLandsTaskWhoseCommitReachedBase(t *testing.T) {
	t.Parallel()
	e := restackOpsSetup(t)
	ctx := context.Background()
	p := e.ids["p"]
	e.smPublish(t, "p")
	e.smMerge(t, "review/"+p, "main")
	e.smDeleteRemote(t, "review/"+p)
	git(t, e.o.Paths.Root, "fetch", "-q", "--prune", "origin")
	tk, _ := e.restackOpsTask(t, p)

	if err := e.ops.DeletedReviewBranch(ctx, tk, errors.New("review branch deleted"), "re-publishing failed"); err != nil {
		t.Fatalf("DeletedReviewBranch = %v", err)
	}
	if got, _ := e.restackOpsTask(t, p); got.Status != store.TaskLanded {
		t.Errorf("%s = %s (%q), want landed", p, got.Status, got.Reason)
	}
	if len(e.landed) != 1 || e.landed[0].TaskID != p || e.landed[0].Method != MethodAncestor {
		t.Errorf("landed %v, want %s by %s", e.landed, p, MethodAncestor)
	}
	if n := e.smEventKinds(t, p)["task-landed"]; n != 1 {
		t.Errorf("task-landed events = %d, want 1", n)
	}
	if len(e.blocked) != 0 {
		t.Errorf("blocked %v, want nothing", e.blocked)
	}
}

func TestRestackOpsDeletedReviewBranchBlocksUnlandedTaskWithCallerText(t *testing.T) {
	t.Parallel()
	e := restackOpsSetup(t)
	ctx := context.Background()
	p := e.ids["p"]
	e.smPublish(t, "p")
	e.smDeleteRemote(t, "review/"+p)
	git(t, e.o.Paths.Root, "fetch", "-q", "--prune", "origin")
	tk, _ := e.restackOpsTask(t, p)

	if err := e.ops.DeletedReviewBranch(ctx, tk, errors.New("review branch deleted"), "re-publishing failed"); err != nil {
		t.Fatalf("DeletedReviewBranch = %v", err)
	}
	got, _ := e.restackOpsTask(t, p)
	if want := "tester: re-publishing failed: review branch deleted"; got.Status != store.TaskBlocked || got.Reason != want {
		t.Errorf("%s = %s (%q), want blocked (%q)", p, got.Status, got.Reason, want)
	}
	if len(e.landed) != 0 {
		t.Errorf("landed %v, want nothing", e.landed)
	}
}

func TestRestackOpsFailedParentIsEmptyWithoutStep(t *testing.T) {
	t.Parallel()
	parent, err := FailedParent[*Result](context.Background(), nil)
	if parent != "" || err != nil {
		t.Errorf("FailedParent(nil) = %q, %v; want \"\", nil", parent, err)
	}
}
