package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

// smEnv is a goal of three verified tasks stacked p <- c <- d, each on its own branch with one
// commit, a bare remote and a forge clone of it that plays the review host.
type smEnv struct {
	o     Options
	bare  string
	forge string
	out   *bytes.Buffer
	ids   map[string]string // local id -> task id
}

func smSetup(t *testing.T) *smEnv {
	t.Helper()
	o, bare := fixture(t)
	ctx := context.Background()
	root := o.Paths.Root
	base := git(t, root, "rev-parse", "HEAD")
	spec := func(id string, deps ...string) taskspec.Spec {
		return taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S", DependsOn: deps}
	}
	pl := plan.Plan{Goal: "stacked merge", Tasks: []taskspec.Spec{spec("p"), spec("c", "p"), spec("d", "c")}}
	raw, _ := json.Marshal(pl)
	g, err := o.Store.CreateGoal(ctx, "stacked merge", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Store.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	e := &smEnv{o: o, bare: bare, ids: map[string]string{}}
	prevName, prevSHA := "main", base
	for _, l := range []string{"p", "c", "d"} {
		id := store.TaskID(g.ID, l)
		e.ids[l] = id
		wt := filepath.Join(t.TempDir(), l)
		name := "mill/" + id
		git(t, root, "worktree", "add", "-q", "-b", name, wt, prevSHA)
		head := writeCommit(t, wt, l+".txt", "work on "+l)
		br := store.Branch{TaskID: id, Name: name, Base: prevName, BaseSHA: prevSHA, StartSHA: prevSHA, HeadSHA: head, GateSHA: head, Worktree: wt}
		if err := o.Store.SaveBranch(ctx, br); err != nil {
			t.Fatal(err)
		}
		if err := o.Store.SetTaskStatus(ctx, id, store.TaskVerified, "", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := o.Store.AppendEvent(ctx, "task-verdict", g.ID, id, map[string]any{"verdict": prompt.VerifierOutput{Verdict: "pass", Summary: "fine"}}); err != nil {
			t.Fatal(err)
		}
		prevName, prevSHA = name, head
	}
	e.out = &bytes.Buffer{}
	e.o.Out = e.out
	e.o.Now = func() time.Time { return time.Unix(0, 0) }
	e.o.SkipCIStatus = true
	e.o.GateSlotPoll = time.Millisecond
	e.o.Home = t.TempDir()
	e.o.Cfg.CleanOnLand = "off"
	e.forge = filepath.Join(t.TempDir(), "forge")
	git(t, t.TempDir(), "clone", "-q", bare, e.forge)
	return e
}

// smPublish publishes local task l.
func (e *smEnv) smPublish(t *testing.T, l string) publish.Result {
	t.Helper()
	r, err := publish.Publish(context.Background(), publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, TaskID: e.ids[l]})
	if err != nil {
		t.Fatalf("publish %s: %v", l, err)
	}
	return r
}

// smMerge merges the remote branch src into the remote branch dst with a merge commit, as the
// review host does when a review is merged.
func (e *smEnv) smMerge(t *testing.T, src, dst string) {
	t.Helper()
	git(t, e.forge, "fetch", "-q", "--prune", "origin")
	git(t, e.forge, "checkout", "-q", "-B", dst, "origin/"+dst)
	git(t, e.forge, "merge", "-q", "--no-ff", "-m", "Merge "+src, "origin/"+src)
	git(t, e.forge, "push", "-q", "origin", dst)
}

// smDeleteRemote deletes the remote branch name.
func (e *smEnv) smDeleteRemote(t *testing.T, name string) {
	t.Helper()
	git(t, e.forge, "push", "-q", "origin", ":"+name)
}

// smRemoteHas reports whether the remote has branch name.
func (e *smEnv) smRemoteHas(t *testing.T, name string) bool {
	t.Helper()
	out := git(t, e.bare, "for-each-ref", "--format=%(refname)", "refs/heads/"+name)
	return out != ""
}

// smSync runs a sync with a fresh log and returns its result and output.
func (e *smEnv) smSync(t *testing.T) (Result, string) {
	t.Helper()
	e.out.Reset()
	res, err := Sync(context.Background(), e.o)
	if err != nil {
		t.Fatal(err)
	}
	return res, e.out.String()
}

// smEventKinds counts the events of task id by kind.
func (e *smEnv) smEventKinds(t *testing.T, id string) map[string]int {
	t.Helper()
	evs, err := e.o.Store.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	n := map[string]int{}
	for _, ev := range evs {
		n[ev.Kind]++
	}
	return n
}

// smPushLog installs a hook on the remote that records every ref update it receives and
// returns the log's path.
func (e *smEnv) smPushLog(t *testing.T) string {
	t.Helper()
	log := filepath.Join(t.TempDir(), "pushes.log")
	hook := filepath.Join(e.bare, "hooks", "pre-receive")
	testenv.WriteExecutable(t, hook, []byte("#!/bin/sh\ncat >> '"+log+"'\n"))
	return log
}

func smRead(t *testing.T, path string) string {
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

func TestSyncBlocksChildMergedIntoLandedParentUntilParentBranchLands(t *testing.T) {
	t.Parallel()
	e := smSetup(t)
	ctx := context.Background()
	p, c, d := e.ids["p"], e.ids["c"], e.ids["d"]

	// The g38 sequence.
	e.smPublish(t, "p")
	e.smPublish(t, "c")
	e.smMerge(t, "review/"+p, "main")
	e.smMerge(t, "review/"+c, "review/"+p)
	e.smDeleteRemote(t, "review/"+c)
	before, _ := e.o.Store.GetBranch(ctx, c)
	beforeEvents := e.smEventKinds(t, c)
	wtHead := git(t, before.Worktree, "rev-parse", "HEAD")
	pushes := e.smPushLog(t)

	res, out := e.smSync(t)
	want := "the review of " + c + " was merged into review/" + p + ", which had already landed, so its changes are not in main; open a pull request from review/" + p + " into main, merge it, then run `mill sync`"
	if want != MergedIntoLandedParentReason(c, "review/"+p, "main") {
		t.Fatalf("reason = %q", MergedIntoLandedParentReason(c, "review/"+p, "main"))
	}
	tk, _ := e.o.Store.GetTask(ctx, c)
	if tk.Status != store.TaskBlocked || tk.Reason != want {
		t.Fatalf("child = %s (%q), want blocked (%q)", tk.Status, tk.Reason, want)
	}
	if tk.RestackBlockedFrom != "" {
		t.Errorf("child is restack-blocked from %s; later syncs would retry it", tk.RestackBlockedFrom)
	}
	if len(res.Blocked) != 1 || res.Blocked[0] != (Blocked{TaskID: c, Reason: want}) {
		t.Errorf("blocked = %+v", res.Blocked)
	}
	if n := strings.Count(out, want); n != 1 {
		t.Errorf("reason printed %d times, want once:\n%s", n, out)
	}
	if len(res.Restacked) != 0 || len(res.Republished) != 0 {
		t.Errorf("restacked = %+v, republished = %+v", res.Restacked, res.Republished)
	}
	if pt, _ := e.o.Store.GetTask(ctx, p); pt.Status != store.TaskLanded {
		t.Errorf("parent status = %s, want landed", pt.Status)
	}
	after, _ := e.o.Store.GetBranch(ctx, c)
	if after != before {
		t.Errorf("child branch changed:\n%+v\nwant\n%+v", after, before)
	}
	if got := git(t, before.Worktree, "rev-parse", "HEAD"); got != wtHead {
		t.Errorf("child worktree head = %s, want %s", got, wtHead)
	}
	if e.smRemoteHas(t, "review/"+c) {
		t.Error("the remote has review/" + c + " again")
	}
	if got := smRead(t, pushes); got != "" {
		t.Errorf("sync pushed to the remote:\n%s", got)
	}
	afterEvents := e.smEventKinds(t, c)
	for _, k := range []string{"task-published", "task-restacked"} {
		if afterEvents[k] != beforeEvents[k] {
			t.Errorf("%s events of the child: %d, want %d", k, afterEvents[k], beforeEvents[k])
		}
	}

	// A second sync neither re-prints the reason nor changes the child.
	res, out = e.smSync(t)
	if strings.Contains(out, c+":") || len(res.Blocked) != 0 || len(res.Landed) != 0 {
		t.Errorf("second sync reports the child: blocked = %+v, landed = %+v\n%s", res.Blocked, res.Landed, out)
	}
	tk2, _ := e.o.Store.GetTask(ctx, c)
	if tk2.Status != store.TaskBlocked || tk2.Reason != want {
		t.Errorf("child after second sync = %s (%q)", tk2.Status, tk2.Reason)
	}
	if b, _ := e.o.Store.GetBranch(ctx, c); b != before {
		t.Errorf("second sync changed the child's branch: %+v", b)
	}
	if got := smRead(t, pushes); got != "" {
		t.Errorf("second sync pushed to the remote:\n%s", got)
	}

	// Once review/p is merged into main, the child lands and its dependent can be published.
	e.smMerge(t, "review/"+p, "main")
	res, out = e.smSync(t)
	if tk, _ := e.o.Store.GetTask(ctx, c); tk.Status != store.TaskLanded {
		t.Fatalf("child status = %s, want landed\n%s", tk.Status, out)
	}
	if !strings.Contains(out, c+": landed in ") {
		t.Errorf("log lacks the child's landed line:\n%s", out)
	}
	if dt, _ := e.o.Store.GetTask(ctx, d); dt.Status != store.TaskVerified {
		t.Fatalf("dependent status = %s, want verified (blocked: %+v)", dt.Status, res.Blocked)
	}
	r := e.smPublish(t, "d")
	if !e.smRemoteHas(t, "review/"+d) {
		t.Errorf("review/%s is not on the remote after publishing it: %+v", d, r)
	}
	if dt, _ := e.o.Store.GetTask(ctx, d); dt.Status != store.TaskPublished {
		t.Errorf("dependent status = %s, want published", dt.Status)
	}
}

// smRestoreAfterDelete publishes p, then, when intoBase, fast-forwards the remote main to its
// review (else moves main on); deletes review/p, fetches, adds a commit to p and has Restore
// re-publish p as a sync does after a restack.
func smRestoreAfterDelete(t *testing.T, intoBase bool) (*smEnv, Result) {
	t.Helper()
	e := smSetup(t)
	ctx := context.Background()
	p := e.ids["p"]
	e.smPublish(t, "p")
	if intoBase {
		git(t, e.bare, "update-ref", "refs/heads/main", "refs/heads/review/"+p)
	} else {
		// main moves on, so the re-publish has a new parent and pushes.
		git(t, e.forge, "checkout", "-q", "-B", "main", "origin/main")
		writeCommit(t, e.forge, "other.txt", "other work")
		git(t, e.forge, "push", "-q", "origin", "main")
	}
	git(t, e.bare, "update-ref", "-d", "refs/heads/review/"+p)
	git(t, e.o.Paths.Root, "fetch", "-q", "--prune", "origin")
	// p has a further change, so the re-publish has something to push.
	br, _ := e.o.Store.GetBranch(ctx, p)
	br.HeadSHA = writeCommit(t, br.Worktree, "p2.txt", "more work on p")
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	if err := e.o.Store.BlockRestack(ctx, p, store.TaskPublished, "restack conflict"); err != nil {
		t.Fatal(err)
	}
	res, err := Restore(ctx, e.o, p, "main")
	if err != nil {
		t.Fatal(err)
	}
	return e, res
}

func TestSyncRepublishOfDeletedReviewBranchLandsTaskAlreadyInBase(t *testing.T) {
	t.Parallel()
	e, res := smRestoreAfterDelete(t, true)
	ctx := context.Background()
	p := e.ids["p"]
	if tk, _ := e.o.Store.GetTask(ctx, p); tk.Status != store.TaskLanded {
		t.Fatalf("status = %s (%q), want landed; blocked = %+v", tk.Status, tk.Reason, res.Blocked)
	}
	if len(res.Landed) != 1 || res.Landed[0].TaskID != p || res.Landed[0].Method != MethodAncestor {
		t.Errorf("landed = %+v", res.Landed)
	}
	if len(res.Blocked) != 0 {
		t.Errorf("blocked = %+v", res.Blocked)
	}
	if !strings.Contains(e.out.String(), p+": landed in ") {
		t.Errorf("log lacks the landed line:\n%s", e.out.String())
	}
	if n := e.smEventKinds(t, p)["task-landed"]; n != 1 {
		t.Errorf("task-landed events = %d, want 1", n)
	}
	if e.smRemoteHas(t, "review/"+p) {
		t.Error("the deleted review branch was pushed again")
	}
}

func TestSyncRepublishOfDeletedReviewBranchNotLandedBlocksWithDeletedText(t *testing.T) {
	t.Parallel()
	e, res := smRestoreAfterDelete(t, false)
	ctx := context.Background()
	p := e.ids["p"]
	tk, _ := e.o.Store.GetTask(ctx, p)
	if tk.Status != store.TaskBlocked || !strings.HasPrefix(tk.Reason, "sync: re-publishing after the restack failed: ") ||
		!strings.Contains(tk.Reason, "was deleted") {
		t.Fatalf("task = %s (%q), want blocked with the deleted-branch text", tk.Status, tk.Reason)
	}
	if len(res.Landed) != 0 {
		t.Errorf("landed = %+v", res.Landed)
	}
}

func TestSyncMergedIntoLandedParentIgnoresMissingRemoteRef(t *testing.T) {
	t.Parallel()
	e := smSetup(t)
	ctx := context.Background()
	p, c := e.ids["p"], e.ids["c"]
	e.smPublish(t, "p")
	e.smPublish(t, "c")
	if err := e.o.Store.SetTaskStatus(ctx, p, store.TaskLanded, "", ""); err != nil {
		t.Fatal(err)
	}
	tk, _ := e.o.Store.GetTask(ctx, c)
	br, _ := e.o.Store.GetBranch(ctx, c)
	// Merge c's review into review/p, but the local repo has not fetched review/p at all.
	e.smMerge(t, "review/"+c, "review/"+p)
	git(t, e.o.Paths.Root, "update-ref", "-d", "refs/remotes/origin/review/"+p)
	if _, _, ok, err := MergedIntoLandedParent(ctx, e.o.Store, e.o.Paths.Root, "origin", tk, br); err != nil || ok {
		t.Errorf("missing ref: ok = %v, err = %v; want false, nil", ok, err)
	}
	git(t, e.o.Paths.Root, "fetch", "-q", "origin")
	parent, ref, ok, err := MergedIntoLandedParent(ctx, e.o.Store, e.o.Paths.Root, "origin", tk, br)
	if err != nil || !ok || parent.ID != p || ref != "review/"+p {
		t.Errorf("after fetch: parent = %s, ref = %q, ok = %v, err = %v", parent.ID, ref, ok, err)
	}
}

func TestSyncStackedMergeStillRestacksChildNotMergedIntoLandedParent(t *testing.T) {
	t.Parallel()
	o, bare := publishedStack(t)
	ctx := context.Background()
	o.SkipCIStatus = true
	o.Cfg.CleanOnLand = "off"
	o.GateSlotPoll = time.Millisecond
	// a's latest review lands; b's review stays open on its own branch.
	git(t, bare, "update-ref", "refs/heads/main", "refs/heads/review/g1/a")
	before, _ := o.Store.GetBranch(ctx, "g1/b")

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Blocked) != 0 {
		t.Fatalf("blocked = %+v", res.Blocked)
	}
	if len(res.Restacked) != 1 || res.Restacked[0].TaskID != "g1/b" || res.Restacked[0].Onto != "main" {
		t.Errorf("restacked = %+v", res.Restacked)
	}
	if len(res.Republished) != 1 || res.Republished[0].TaskID != "g1/b" {
		t.Errorf("republished = %+v", res.Republished)
	}
	after, _ := o.Store.GetBranch(ctx, "g1/b")
	if after.PublishedSHA == before.PublishedSHA || git(t, bare, "rev-parse", "refs/heads/review/g1/b") != after.PublishedSHA {
		t.Errorf("review/g1/b not re-published: before %s, after %s", before.PublishedSHA, after.PublishedSHA)
	}
	if tk, _ := o.Store.GetTask(ctx, "g1/b"); tk.Status != store.TaskPublished {
		t.Errorf("child status = %s, want published", tk.Status)
	}
}
