package keeper

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/syncer"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

const ksmChild = "g1/c"

// ksmEnv is the keeper env with a child task g1/c stacked on g1/a (the parent), each with one
// commit, and a forge clone of the remote that plays the review host.
type ksmEnv struct {
	*env
	forge string
}

func ksmSetup(t *testing.T) *ksmEnv {
	t.Helper()
	e := setupWith(t, "true", runner.Script{}, taskspec.Spec{ID: "c", Title: "Task c", Kind: "implement", Spec: "add c",
		Acceptance: []string{"c exists"}, Owns: []string{}, Size: "S", DependsOn: []string{"a"}})
	ctx := context.Background()
	wt := filepath.Join(t.TempDir(), "c")
	name := "mill/" + ksmChild
	git(t, e.root, "worktree", "add", "-q", "-b", name, wt, e.head)
	head := writeCommit(t, wt, "c.txt", "child\n", "work on c")
	if err := e.o.Store.SaveBranch(ctx, store.Branch{TaskID: ksmChild, Name: name, Base: "mill/" + taskID, BaseSHA: e.head,
		StartSHA: e.head, HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.o.Store.AppendEvent(ctx, "task-verdict", "g1", ksmChild, map[string]any{"attempt": 1, "head": head,
		"verdict": map[string]any{"verdict": "pass", "summary": "fine", "findings": []any{}}}); err != nil {
		t.Fatal(err)
	}
	if err := e.o.Store.SetTaskStatus(ctx, ksmChild, store.TaskVerified, "", ""); err != nil {
		t.Fatal(err)
	}
	e.o.Now = func() time.Time { return time.Unix(0, 0) }
	e.o.GateSlotPoll = time.Millisecond
	e.o.Cfg.CleanOnLand = "off"
	forge := filepath.Join(t.TempDir(), "forge")
	git(t, t.TempDir(), "clone", "-q", e.bare, forge)
	return &ksmEnv{env: e, forge: forge}
}

func (e *ksmEnv) ksmPublish(t *testing.T, id string) {
	t.Helper()
	if _, err := publish.Publish(context.Background(), publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: id}); err != nil {
		t.Fatalf("publish %s: %v", id, err)
	}
}

// ksmMerge merges the remote branch src into the remote branch dst with a merge commit, as the
// review host does when a review is merged.
func (e *ksmEnv) ksmMerge(t *testing.T, src, dst string) {
	t.Helper()
	git(t, e.forge, "fetch", "-q", "--prune", "origin")
	git(t, e.forge, "checkout", "-q", "-B", dst, "origin/"+dst)
	git(t, e.forge, "merge", "-q", "--no-ff", "-m", "Merge "+src, "origin/"+src)
	git(t, e.forge, "push", "-q", "origin", dst)
}

// ksmG38 publishes parent and child, merges the parent's review into main, then the child's
// review into the parent's review branch, and deletes the child's review branch. When
// conflict, main then moves on c.txt so that the child conflicts with it.
func (e *ksmEnv) ksmG38(t *testing.T, conflict bool) {
	t.Helper()
	e.ksmPublish(t, taskID)
	e.ksmPublish(t, ksmChild)
	e.ksmMerge(t, publish.ReviewRef(taskID), "main")
	e.ksmMerge(t, publish.ReviewRef(ksmChild), publish.ReviewRef(taskID))
	git(t, e.forge, "push", "-q", "origin", ":"+publish.ReviewRef(ksmChild))
	if conflict {
		git(t, e.forge, "checkout", "-q", "-B", "main", "origin/main")
		writeCommit(t, e.forge, "c.txt", "main's own c\n", "main adds c.txt")
		git(t, e.forge, "push", "-q", "origin", "main")
	}
}

// ksmPushLog installs a hook on the remote that records every ref update it receives and
// returns the log's path.
func (e *ksmEnv) ksmPushLog(t *testing.T) string {
	t.Helper()
	log := filepath.Join(t.TempDir(), "pushes.log")
	hook := filepath.Join(e.bare, "hooks", "pre-receive")
	testenv.WriteExecutable(t, hook, []byte("#!/bin/sh\ncat >> '"+log+"'\n"))
	return log
}

func ksmRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ksmKeeper is a keeper over the env as Pass builds it, for driving its paths directly after
// the parent was marked landed (as sync does) and the remote fetched.
func (e *ksmEnv) ksmKeeper(t *testing.T) (*keeper, *Result) {
	t.Helper()
	ctx := context.Background()
	if err := e.o.Store.SetTaskStatus(ctx, taskID, store.TaskLanded, "", ""); err != nil {
		t.Fatal(err)
	}
	git(t, e.root, "fetch", "-q", "--prune", "origin")
	o := e.o
	o.Claimer = store.NewClaimer("keep")
	res := &Result{}
	return &keeper{Options: o, upstream: o.Cfg.Remote + "/" + o.Cfg.BaseBranch, res: res}, res
}

func ksmWant() string {
	return syncer.MergedIntoLandedParentReason(ksmChild, publish.ReviewRef(taskID), "main")
}

func (e *ksmEnv) ksmRebased(t *testing.T) int {
	t.Helper()
	evs, err := e.o.Store.TaskEvents(context.Background(), ksmChild)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Kind == "task-restacked" {
			n++
		}
	}
	return n
}

// ksmAssertUntouched checks the child is blocked with the reason, its branch and worktree are
// unchanged, nothing was pushed and the resolver never ran.
func (e *ksmEnv) ksmAssertUntouched(t *testing.T, before store.Branch, wtHead, pushes string) {
	t.Helper()
	ctx := context.Background()
	tk, _ := e.o.Store.GetTask(ctx, ksmChild)
	if tk.Status != store.TaskBlocked || tk.Reason != ksmWant() {
		t.Fatalf("child = %s (%q), want blocked (%q)\n%s", tk.Status, tk.Reason, ksmWant(), e.out)
	}
	if after, _ := e.o.Store.GetBranch(ctx, ksmChild); after != before {
		t.Errorf("child branch changed:\n%+v\nwant\n%+v", after, before)
	}
	if got := git(t, before.Worktree, "rev-parse", "HEAD"); got != wtHead {
		t.Errorf("child worktree head = %s, want %s", got, wtHead)
	}
	if in, err := rebaseInProgress(ctx, before.Worktree); err != nil || in {
		t.Errorf("rebase in progress = %v, %v", in, err)
	}
	if n := e.ksmRebased(t); n != 0 {
		t.Errorf("child restacked %d times", n)
	}
	if got := ksmRead(t, pushes); got != "" {
		t.Errorf("pushed to the remote:\n%s", got)
	}
	if n := e.roleCalls(runner.RoleResolver); n != 0 {
		t.Errorf("resolver ran %d times", n)
	}
}

func TestKeepBlocksStackedMergeChildConflictingWithBaseAndPushesNothing(t *testing.T) {
	t.Parallel()
	e := ksmSetup(t)
	ctx := context.Background()
	e.ksmG38(t, true)
	before, _ := e.o.Store.GetBranch(ctx, ksmChild)
	wtHead := git(t, before.Worktree, "rev-parse", "HEAD")
	pushes := e.ksmPushLog(t)

	res := e.pass(t)
	e.ksmAssertUntouched(t, before, wtHead, pushes)
	if pt, _ := e.o.Store.GetTask(ctx, taskID); pt.Status != store.TaskLanded {
		t.Errorf("parent status = %s, want landed", pt.Status)
	}
	blocked := 0
	for _, b := range res.Blocked {
		if b == (Blocked{TaskID: ksmChild, Reason: ksmWant()}) {
			blocked++
		}
	}
	for _, b := range res.Sync.Blocked {
		if b.TaskID == ksmChild && b.Reason == ksmWant() {
			blocked++
		}
	}
	if blocked != 1 {
		t.Errorf("child reported blocked %d times: keep %+v, sync %+v", blocked, res.Blocked, res.Sync.Blocked)
	}
	if len(res.Rebased) != 0 || len(res.Republished) != 0 || len(res.Sync.Republished) != 0 {
		t.Errorf("rebased = %+v, republished = %+v / %+v", res.Rebased, res.Republished, res.Sync.Republished)
	}
	if n := strings.Count(e.out.String(), ksmWant()); n != 1 {
		t.Errorf("reason printed %d times, want once:\n%s", n, e.out)
	}

	// A later pass neither re-prints the reason nor touches the child.
	e.out.Reset()
	res = e.pass(t)
	if strings.Contains(e.out.String(), ksmWant()) || len(res.Blocked) != 0 || len(res.Sync.Blocked) != 0 {
		t.Errorf("second pass reports the child: keep %+v, sync %+v\n%s", res.Blocked, res.Sync.Blocked, e.out)
	}
	e.ksmAssertUntouched(t, before, wtHead, pushes)
}

func TestKeepTaskBlocksConflictingChildMergedIntoLandedParentWithoutRebasing(t *testing.T) {
	t.Parallel()
	e := ksmSetup(t)
	ctx := context.Background()
	e.ksmG38(t, true)
	before, _ := e.o.Store.GetBranch(ctx, ksmChild)
	wtHead := git(t, before.Worktree, "rev-parse", "HEAD")
	pushes := e.ksmPushLog(t)
	k, res := e.ksmKeeper(t)

	tk, _ := e.o.Store.GetTask(ctx, ksmChild)
	if err := k.task(ctx, tk, before); err != nil {
		t.Fatalf("task: %v\n%s", err, e.out)
	}
	e.ksmAssertUntouched(t, before, wtHead, pushes)
	if len(res.Blocked) != 1 || res.Blocked[0] != (Blocked{TaskID: ksmChild, Reason: ksmWant()}) {
		t.Errorf("blocked = %+v", res.Blocked)
	}
	if n := strings.Count(e.out.String(), ksmWant()); n != 1 {
		t.Errorf("reason printed %d times, want once:\n%s", n, e.out)
	}
	if strings.Contains(e.out.String(), "rebasing") {
		t.Errorf("the keeper set out to rebase the child:\n%s", e.out)
	}
}

// ksmRepublishDeleted gives the child a further commit and has the keeper re-publish it after
// its review branch was deleted; merged says whether the review was merged into the parent's
// review branch first.
func ksmRepublishDeleted(t *testing.T, merged bool) (*ksmEnv, *Result, string) {
	t.Helper()
	e := ksmSetup(t)
	ctx := context.Background()
	if merged {
		e.ksmG38(t, false)
	} else {
		e.ksmPublish(t, taskID)
		e.ksmPublish(t, ksmChild)
		e.ksmMerge(t, publish.ReviewRef(taskID), "main")
		git(t, e.forge, "push", "-q", "origin", ":"+publish.ReviewRef(ksmChild))
	}
	// As a restack onto main would: the child moves off the landed parent's branch and gets a
	// further commit, so the re-publish has something to push.
	git(t, e.root, "fetch", "-q", "origin")
	br, _ := e.o.Store.GetBranch(ctx, ksmChild)
	tip := git(t, e.root, "rev-parse", "refs/remotes/origin/main")
	git(t, br.Worktree, "rebase", "-q", "--onto", tip, br.StartSHA)
	br.Base, br.BaseSHA, br.StartSHA = "main", tip, tip
	br.HeadSHA = writeCommit(t, br.Worktree, "c2.txt", "more\n", "more work on c")
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	pushes := e.ksmPushLog(t)
	k, res := e.ksmKeeper(t)
	if err := k.claims().WithClaim(ctx, ksmChild, store.TaskPublished, func() error {
		return k.republishWith(ctx, ksmChild, true)
	}); err != nil {
		t.Fatalf("republish: %v\n%s", err, e.out)
	}
	return e, res, pushes
}

func TestKeepRepublishOfDeletedBranchMergedIntoLandedParentBlocksWithReason(t *testing.T) {
	t.Parallel()
	e, res, pushes := ksmRepublishDeleted(t, true)
	tk, _ := e.o.Store.GetTask(context.Background(), ksmChild)
	if tk.Status != store.TaskBlocked || tk.Reason != ksmWant() {
		t.Fatalf("child = %s (%q), want blocked (%q)\n%s", tk.Status, tk.Reason, ksmWant(), e.out)
	}
	if len(res.Blocked) != 1 || res.Blocked[0] != (Blocked{TaskID: ksmChild, Reason: ksmWant()}) {
		t.Errorf("blocked = %+v", res.Blocked)
	}
	if len(res.Republished) != 0 {
		t.Errorf("republished = %+v", res.Republished)
	}
	if got := ksmRead(t, pushes); got != "" {
		t.Errorf("pushed to the remote:\n%s", got)
	}
}

func TestKeepRepublishOfDeletedBranchNotMergedIntoParentBlocksWithDeletedText(t *testing.T) {
	t.Parallel()
	e, res, pushes := ksmRepublishDeleted(t, false)
	tk, _ := e.o.Store.GetTask(context.Background(), ksmChild)
	if tk.Status != store.TaskBlocked || !strings.HasPrefix(tk.Reason, "keeper: re-publishing failed: ") ||
		!strings.Contains(tk.Reason, "was deleted") {
		t.Fatalf("child = %s (%q), want blocked with the deleted-branch text", tk.Status, tk.Reason)
	}
	if len(res.Blocked) != 1 || res.Blocked[0].Reason != tk.Reason {
		t.Errorf("blocked = %+v", res.Blocked)
	}
	if got := ksmRead(t, pushes); got != "" {
		t.Errorf("pushed to the remote:\n%s", got)
	}
}
