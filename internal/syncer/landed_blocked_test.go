package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// lbFixture is fixture with a clock injected, a captured log, and each id in published set to
// status published with its branch head recorded as the published commit.
func lbFixture(t *testing.T, published []string, ids ...string) (Options, string, *bytes.Buffer) {
	t.Helper()
	o, bare := fixture(t, ids...)
	ctx := context.Background()
	for _, id := range published {
		br, err := o.Store.GetBranch(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		br.PublishedRef, br.PublishedSHA = "review/"+id, br.HeadSHA
		if err := o.Store.SaveBranch(ctx, br); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, o.Store, id, store.TaskPublished)
	}
	var out bytes.Buffer
	o.Out = &out
	o.Now = func() time.Time { return time.Unix(0, 0) }
	o.SkipCIStatus = true
	return o, bare, &out
}

// lbSpec is a minimal task spec for id.
func lbSpec(id string) taskspec.Spec {
	return taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Size: "S"}
}

// lbBlock blocks task id with reason.
func lbBlock(t *testing.T, o Options, id, reason string) {
	t.Helper()
	if err := o.Store.SetTaskStatus(context.Background(), id, store.TaskBlocked, "", reason); err != nil {
		t.Fatal(err)
	}
}

// lbMergeIntoRemote pushes the task branches of ids, in order, onto the remote main and
// returns the remote main's new head.
func lbMergeIntoRemote(t *testing.T, o Options, bare string, ids ...string) string {
	t.Helper()
	for _, id := range ids {
		git(t, o.Paths.Root, "push", "-q", bare, "mill/t/"+id+":refs/heads/"+id)
	}
	forge := t.TempDir() + "/forge"
	git(t, t.TempDir(), "clone", "-q", bare, forge)
	git(t, forge, "checkout", "-q", "-B", "main", "origin/main")
	for _, id := range ids {
		git(t, forge, "merge", "-q", "--no-ff", "-m", "Merge "+id, "origin/"+id)
	}
	git(t, forge, "push", "-q", "origin", "main")
	return git(t, forge, "rev-parse", "HEAD")
}

// lbLandedEvents returns the data of every task-landed event of task id.
func lbLandedEvents(t *testing.T, o Options, id string) []map[string]string {
	t.Helper()
	evs, err := o.Store.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]string
	for _, e := range evs {
		if e.Kind != "task-landed" {
			continue
		}
		var d map[string]string
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		got = append(got, d)
	}
	return got
}

func TestSyncMarksBlockedPublishedTaskLandedOnceMerged(t *testing.T) {
	t.Parallel()
	o, bare, out := lbFixture(t, []string{"blk", "pub"}, "blk", "pub")
	ctx := context.Background()
	// blk's re-publish failed after it was first published.
	lbBlock(t, o, "blk", "re-publish failed: push rejected")
	lbMergeIntoRemote(t, o, bare, "blk", "pub")

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	landed := map[string]Landed{}
	for _, l := range res.Landed {
		landed[l.TaskID] = l
	}
	if len(res.Landed) != 2 || landed["blk"].TaskID == "" || landed["pub"].TaskID == "" {
		t.Fatalf("landed = %+v", res.Landed)
	}
	for _, id := range []string{"blk", "pub"} {
		if tk, _ := o.Store.GetTask(ctx, id); tk.Status != store.TaskLanded {
			t.Errorf("%s status = %s, want landed", id, tk.Status)
		}
		br, _ := o.Store.GetBranch(ctx, id)
		evs := lbLandedEvents(t, o, id)
		if len(evs) != 1 || evs[0]["published_sha"] != br.PublishedSHA || evs[0]["commit"] != landed[id].Commit ||
			evs[0]["method"] != landed[id].Method {
			t.Errorf("%s task-landed events = %v", id, evs)
		}
		line := id + ": landed in "
		if !strings.Contains(out.String(), line) || !strings.Contains(out.String(), "("+landed[id].Method+")") {
			t.Errorf("log lacks %q line:\n%s", line, out.String())
		}
	}
	if claims, err := o.Store.ClaimedTasks(ctx); err != nil || len(claims) != 0 {
		t.Errorf("claims left = %+v, %v", claims, err)
	}

	// A further sync finds nothing new.
	res, err = Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Landed) != 0 {
		t.Errorf("second sync landed = %+v", res.Landed)
	}
}

func TestSyncLeavesNeverPublishedTaskBlockedEvenWhenMerged(t *testing.T) {
	t.Parallel()
	o, bare, _ := lbFixture(t, nil, "never")
	ctx := context.Background()
	reason := "gate failed: tests red"
	lbBlock(t, o, "never", reason)
	lbMergeIntoRemote(t, o, bare, "never")

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Landed) != 0 {
		t.Errorf("landed = %+v", res.Landed)
	}
	tk, _ := o.Store.GetTask(ctx, "never")
	if tk.Status != store.TaskBlocked || tk.Reason != reason {
		t.Errorf("task = %s (%q), want blocked (%q)", tk.Status, tk.Reason, reason)
	}
	if evs := lbLandedEvents(t, o, "never"); len(evs) != 0 {
		t.Errorf("task-landed events = %v", evs)
	}
}

func TestSyncLeavesBlockedPublishedTaskBlockedWhileNotLanded(t *testing.T) {
	t.Parallel()
	o, _, _ := lbFixture(t, []string{"blk"}, "blk")
	ctx := context.Background()
	reason := "re-publish failed: push rejected"
	lbBlock(t, o, "blk", reason)

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Landed) != 0 {
		t.Errorf("landed = %+v", res.Landed)
	}
	tk, _ := o.Store.GetTask(ctx, "blk")
	if tk.Status != store.TaskBlocked || tk.Reason != reason {
		t.Errorf("task = %s (%q), want blocked (%q)", tk.Status, tk.Reason, reason)
	}
	if evs := lbLandedEvents(t, o, "blk"); len(evs) != 0 {
		t.Errorf("task-landed events = %v", evs)
	}
}

func TestSyncLeavesBlockedTaskWithoutBranchBlocked(t *testing.T) {
	t.Parallel()
	o, _, _ := lbFixture(t, nil)
	ctx := context.Background()
	if err := o.Store.CreateTask(ctx, lbSpec("nobranch")); err != nil {
		t.Fatal(err)
	}
	lbBlock(t, o, "nobranch", "needs input")

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Landed) != 0 {
		t.Errorf("landed = %+v", res.Landed)
	}
	if tk, _ := o.Store.GetTask(ctx, "nobranch"); tk.Status != store.TaskBlocked {
		t.Errorf("status = %s, want blocked", tk.Status)
	}
}
