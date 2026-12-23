package syncer

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
)

// mmEnv is smSetup with p and c published and c changed since, so a sync re-publishes c into
// the review of p. fetches counts the sync's pass fetches; onRefetch, when set, runs before
// every fetch but the first, as the review host acting between them.
type mmEnv struct {
	*smEnv
	fetches   atomic.Int32
	onRefetch func()
}

func mmSetup(t *testing.T) *mmEnv {
	t.Helper()
	e := &mmEnv{smEnv: smSetup(t)}
	ctx := context.Background()
	e.smPublish(t, "p")
	e.smPublish(t, "c")
	br, err := e.o.Store.GetBranch(ctx, e.ids["c"])
	if err != nil {
		t.Fatal(err)
	}
	head := writeCommit(t, br.Worktree, "c2.txt", "more work on c")
	br.HeadSHA, br.GateSHA = head, head
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	e.o.Cfg.CheckCmd = "true"
	e.o.PassFetch = func(ctx context.Context, dir, remote string) error {
		if e.fetches.Add(1) > 1 && e.onRefetch != nil {
			e.onRefetch()
		}
		return gitx.Fetch(ctx, dir, remote)
	}
	return e
}

// mmMissingEvents counts the sync-merge-missing events of c.
func (e *mmEnv) mmMissingEvents(t *testing.T) int {
	t.Helper()
	return e.smEventKinds(t, e.ids["c"])["sync-merge-missing"]
}

func TestSyncRefetchesBaseAndRepublishesChildWhenMergeMissingAppears(t *testing.T) {
	t.Parallel()
	e := mmSetup(t)
	ctx := context.Background()
	p, c := e.ids["p"], e.ids["c"]
	fpForge(t, e.smEnv, false)
	e.onRefetch = func() { e.smMerge(t, "review/"+p, "main") }
	before := git(t, e.bare, "rev-parse", "refs/heads/review/"+c)

	res, out := e.smSync(t)
	if n := e.fetches.Load(); n != 2 {
		t.Errorf("the sync fetched %d times, want 2 (once more for the missing merge)\n%s", n, out)
	}
	if pt, _ := e.o.Store.GetTask(ctx, p); pt.Status != store.TaskLanded {
		t.Fatalf("parent = %s, want landed\n%s", pt.Status, out)
	}
	if ct, _ := e.o.Store.GetTask(ctx, c); ct.Status != store.TaskPublished {
		t.Fatalf("child = %s (%q), want published (blocked %+v)\n%s", ct.Status, ct.Reason, res.Blocked, out)
	}
	if got := git(t, e.bare, "rev-parse", "refs/heads/review/"+c); got == before {
		t.Errorf("review/%s was not re-published\n%s", c, out)
	}
	if n := e.mmMissingEvents(t); n != 0 {
		t.Errorf("%d sync-merge-missing events, want none: the refetch found the merge", n)
	}
}

func TestSyncMergeMissingOncePassSkipsChildAndRecordsEvent(t *testing.T) {
	t.Parallel()
	e := mmSetup(t)
	ctx := context.Background()
	p, c := e.ids["p"], e.ids["c"]
	fpForge(t, e.smEnv, false)
	before := git(t, e.bare, "rev-parse", "refs/heads/review/"+c)

	res, out := e.smSync(t)
	if n := e.fetches.Load(); n != 2 {
		t.Errorf("the sync fetched %d times, want 2\n%s", n, out)
	}
	ct, _ := e.o.Store.GetTask(ctx, c)
	if ct.Status != store.TaskPublished {
		t.Fatalf("child = %s (%q), want still published\n%s", ct.Status, ct.Reason, out)
	}
	want := "parent merged on the forge but not yet in main; skipped for this pass"
	skipped := false
	for _, sk := range res.Skipped {
		skipped = skipped || (sk.TaskID == c && sk.Reason == want)
	}
	if !skipped || len(res.Blocked) != 0 {
		t.Errorf("skipped = %+v, blocked = %+v; want %s skipped with %q", res.Skipped, res.Blocked, c, want)
	}
	if !strings.Contains(out, c+": skipped: "+want) {
		t.Errorf("log lacks the skip of %s:\n%s", c, out)
	}
	if n := e.mmMissingEvents(t); n != 1 {
		t.Errorf("%d sync-merge-missing events, want 1", n)
	}
	if got := git(t, e.bare, "rev-parse", "refs/heads/review/"+c); got != before {
		t.Errorf("review/%s moved from %s to %s", c, before, got)
	}
	if pt, _ := e.o.Store.GetTask(ctx, p); pt.Status != store.TaskPublished {
		t.Errorf("parent = %s, want published", pt.Status)
	}
}

func TestSyncMergeMissingAgainNextPassBlocksChild(t *testing.T) {
	t.Parallel()
	e := mmSetup(t)
	ctx := context.Background()
	p, c := e.ids["p"], e.ids["c"]
	fpForge(t, e.smEnv, false)
	before := git(t, e.bare, "rev-parse", "refs/heads/review/"+c)

	if _, out := e.smSync(t); e.mmMissingEvents(t) != 1 {
		t.Fatalf("the first sync recorded %d sync-merge-missing events, want 1\n%s", e.mmMissingEvents(t), out)
	}
	res, out := e.smSync(t)
	ct, _ := e.o.Store.GetTask(ctx, c)
	if ct.Status != store.TaskBlocked {
		t.Fatalf("child = %s (%q), want blocked\n%s", ct.Status, ct.Reason, out)
	}
	for _, w := range []string{"sync: not re-published: review/" + p + ", the review branch of its parent " + p + ", was merged into main on origin",
		"the review of " + p + " is not in main", "`mill sync`"} {
		if !strings.Contains(ct.Reason, w) {
			t.Errorf("reason lacks %q: %q", w, ct.Reason)
		}
	}
	if len(res.Blocked) != 1 || res.Blocked[0].TaskID != c {
		t.Errorf("blocked = %+v, want %s", res.Blocked, c)
	}
	if got := git(t, e.bare, "rev-parse", "refs/heads/review/"+c); got != before {
		t.Errorf("review/%s moved from %s to %s", c, before, got)
	}
}

func TestSyncBlocksChildOfDeletedParentReviewAtOnceNotMergeMissing(t *testing.T) {
	t.Parallel()
	e := mmSetup(t)
	ctx := context.Background()
	p, c := e.ids["p"], e.ids["c"]
	e.smDeleteRemote(t, "review/"+p)

	res, out := e.smSync(t)
	ct, _ := e.o.Store.GetTask(ctx, c)
	if ct.Status != store.TaskBlocked {
		t.Fatalf("child = %s (%q), want blocked\n%s", ct.Status, ct.Reason, out)
	}
	if !strings.Contains(ct.Reason, "review/"+p+", the review branch of its parent "+p+", was deleted on origin") {
		t.Errorf("reason = %q, want the deleted-review message", ct.Reason)
	}
	if len(res.Blocked) != 1 || res.Blocked[0].TaskID != c {
		t.Errorf("blocked = %+v, want %s", res.Blocked, c)
	}
	if n := e.fetches.Load(); n != 1 {
		t.Errorf("the sync fetched %d times, want 1: a deleted review is not refetched for", n)
	}
	if n := e.mmMissingEvents(t); n != 0 {
		t.Errorf("%d sync-merge-missing events, want none", n)
	}
}
