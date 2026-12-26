package publish

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// wantQueued fails t unless err is the refusal of task id that waits for parent to land.
func wantQueued(t *testing.T, err error, id, parent string) {
	t.Helper()
	var re *RefusedError
	if !errors.As(err, &re) || re.Parent != parent || re.Restack || re.RestackParent {
		t.Fatalf("publish of %s = %v, want a refusal naming %s", id, err, parent)
	}
	want := "task " + id + " is stacked on " + parent + ", which is published; it publishes once " + parent + " has landed"
	if re.Msg != want {
		t.Errorf("refusal = %q, want %q", re.Msg, want)
	}
}

func remoteHasBranch(t *testing.T, o Options, ref string) bool {
	t.Helper()
	bare := strings.TrimSpace(git(t, o.Paths.Root, "remote", "get-url", "origin"))
	_, err := gitx.RevParse(context.Background(), bare, "refs/heads/"+ref)
	return err == nil
}

func TestPublishQueuesChildOfUnlandedParent(t *testing.T) {
	t.Parallel()
	o, a, b := stackedFixture(t)
	o.Cfg.PublishStacked = false
	ctx := context.Background()
	o.TaskID = a.TaskID
	if _, err := Publish(ctx, o); err != nil {
		t.Fatal(err)
	}
	o.TaskID = b.TaskID
	_, err := Publish(ctx, o)
	wantQueued(t, err, b.TaskID, a.TaskID)
	if remoteHasBranch(t, o, ReviewRef(b.TaskID)) {
		t.Errorf("remote has %s, want nothing pushed for %s", ReviewRef(b.TaskID), b.TaskID)
	}
	br, err := o.Store.GetBranch(ctx, b.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if br.PublishedRef != "" || br.PublishedSHA != "" {
		t.Errorf("b's branch records published %s @%s, want nothing", br.PublishedRef, br.PublishedSHA)
	}
	if tk, err := o.Store.GetTask(ctx, b.TaskID); err != nil || tk.Status != store.TaskVerified {
		t.Errorf("b = %+v, %v; want verified", tk, err)
	}
}

func TestPublishQueuedChildPublishesOntoBaseOnceParentLanded(t *testing.T) {
	t.Parallel()
	o, a, b := stackedFixture(t)
	o.Cfg.PublishStacked = false
	ctx := context.Background()
	o.TaskID = a.TaskID
	if _, err := Publish(ctx, o); err != nil {
		t.Fatal(err)
	}
	root := o.Paths.Root
	git(t, root, "merge", "-q", "--ff-only", a.HeadSHA)
	git(t, root, "push", "-q", "origin", "main")
	storetest.SetStatus(t, o.Store, a.TaskID, store.TaskLanded)
	cur, err := o.Store.GetBranch(ctx, b.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	cur.Base, cur.BaseSHA = "main", a.HeadSHA
	if err := o.Store.SaveBranch(ctx, cur); err != nil {
		t.Fatal(err)
	}
	o.TaskID = b.TaskID
	res, err := Publish(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Onto != "main" || res.Republish {
		t.Errorf("result = %+v, want a first publish onto main", res)
	}
}

func TestPublishStackedConfigPublishesOnTheParentsReview(t *testing.T) {
	t.Parallel()
	o, a, b := stackedFixture(t)
	o.Cfg.PublishStacked = true
	ctx := context.Background()
	o.TaskID = a.TaskID
	aRes, err := Publish(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	o.TaskID = b.TaskID
	res, err := Publish(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Onto != ReviewRef(a.TaskID) || res.Parent != aRes.SHA {
		t.Errorf("b was published on %s at %s, want %s at %s", res.Onto, res.Parent, ReviewRef(a.TaskID), aRes.SHA)
	}
	if !remoteHasBranch(t, o, ReviewRef(b.TaskID)) {
		t.Errorf("remote lacks %s", ReviewRef(b.TaskID))
	}
}

func TestPublishRepublishesAnAlreadyStackedChildOnItsParent(t *testing.T) {
	t.Parallel()
	o, a, b := stackedFixture(t)
	ctx := context.Background()
	for _, id := range []string{a.TaskID, b.TaskID} {
		o.TaskID = id
		if _, err := Publish(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	// publish_stacked is turned off; a moves and is published again; b is restacked onto it.
	o.Cfg.PublishStacked = false
	a2 := advance(t, o, a, "more.txt")
	o.TaskID = a.TaskID
	aRes, err := Publish(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	cur, err := o.Store.GetBranch(ctx, b.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	git(t, cur.Worktree, "rebase", "-q", "--onto", a2.HeadSHA, a.HeadSHA)
	head := git(t, cur.Worktree, "rev-parse", "HEAD")
	cur.BaseSHA, cur.StartSHA, cur.HeadSHA, cur.GateSHA = a2.HeadSHA, a2.HeadSHA, head, head
	if err := o.Store.SaveBranch(ctx, cur); err != nil {
		t.Fatal(err)
	}
	o.TaskID = b.TaskID
	res, err := Publish(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Republish || res.Onto != ReviewRef(a.TaskID) || res.Parent != aRes.SHA {
		t.Errorf("result = %+v, want a re-publish on %s at %s", res, ReviewRef(a.TaskID), aRes.SHA)
	}
}

func TestPublishQueuesFanInChildOfUnlandedDeepestParent(t *testing.T) {
	t.Parallel()
	f := newLandedDepStack(t, true) // c depends on d (landed) and p (published)
	f.o.Cfg.PublishStacked = false
	f.restackParent(t)
	_, err := Publish(context.Background(), f.o)
	wantQueued(t, err, f.c.TaskID, f.p.TaskID)
	if f.remoteHas(t, ReviewRef(f.c.TaskID)) {
		t.Errorf("remote has %s, want nothing pushed", ReviewRef(f.c.TaskID))
	}
}

func TestPublishQueuesChildOfEmptyParentOnUnlandedReview(t *testing.T) {
	t.Parallel()
	e := newEmptyStack(t)
	e.o.Cfg.PublishStacked = false
	e.approve(t, e.b)
	_, err := e.publish(e.c)
	wantQueued(t, err, e.c.TaskID, e.a.TaskID)
	if remoteHasBranch(t, e.o, ReviewRef(e.c.TaskID)) {
		t.Errorf("remote has %s, want nothing pushed", ReviewRef(e.c.TaskID))
	}
}
