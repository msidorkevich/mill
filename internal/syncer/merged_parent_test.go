package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// mpEnv is the stacked goal of smSetup with p and c published and p changed and re-published
// since, so a sync restacks c onto p's new head and re-publishes it. The gate of c's first
// restack runs action against the remote, as a review host acting while the sync runs.
type mpEnv struct {
	*smEnv
	hookLog string
}

// mpSetup builds the goal; action is shell run once, in the forge clone, during c's gate.
func mpSetup(t *testing.T, action func(e *smEnv) string) *mpEnv {
	t.Helper()
	e := smSetup(t)
	ctx := context.Background()
	p := e.ids["p"]
	e.smPublish(t, "p")
	e.smPublish(t, "c")
	br, err := e.o.Store.GetBranch(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	head := writeCommit(t, br.Worktree, "p2.txt", "more work on p")
	br.HeadSHA, br.GateSHA = head, head
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	e.smPublish(t, "p")

	dir := t.TempDir()
	marker := filepath.Join(dir, "acted")
	// Only c's worktree has c.txt without d.txt; the marker makes it act once.
	script := "set -e\nif [ -f c.txt ] && [ ! -f d.txt ] && [ ! -e '" + marker + "' ]; then\n  touch '" + marker + "'\n  cd '" + e.forge + "'\n" + action(e) + "\nfi\n"
	path := filepath.Join(dir, "gate.sh")
	if err := os.WriteFile(path, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	m := &mpEnv{smEnv: e, hookLog: filepath.Join(dir, "hook.log")}
	e.o.Cfg.CheckCmd = "sh '" + path + "'"
	e.o.Cfg.OnUpdate = "cat >> '" + m.hookLog + "'"
	return m
}

// mpMergeParent is the action that merges review/<p> into main on the remote.
func mpMergeParent(e *smEnv) string {
	g := "git -c user.name=t -c user.email=t@t -c commit.gpgsign=false "
	return g + "fetch -q --prune origin\n" + g + "checkout -q -B main origin/main\n" +
		g + "merge -q --no-ff -m 'Merge review/" + e.ids["p"] + "' origin/review/" + e.ids["p"] + "\n" + g + "push -q origin main"
}

// mpHookDocs reads the hook documents written for task id.
func (e *mpEnv) mpHookDocs(t *testing.T, id string) []map[string]any {
	t.Helper()
	f, err := os.Open(e.hookLog)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var docs []map[string]any
	dec := json.NewDecoder(f)
	for {
		var d map[string]any
		if err := dec.Decode(&d); errors.Is(err, io.EOF) {
			return docs
		} else if err != nil {
			t.Fatal(err)
		}
		if d["task_id"] == id {
			docs = append(docs, d)
		}
	}
}

// mpChildOnBase checks that c was published once, targeting main with review/<p> as its
// previous base, on top of the remote main (the publish parent check retargeted it), and
// that the next sync restacks c's branch onto main.
func (e *mpEnv) mpChildOnBase(t *testing.T, res Result, out string) {
	t.Helper()
	ctx := context.Background()
	p, c := e.ids["p"], e.ids["c"]
	pt, _ := e.o.Store.GetTask(ctx, p)
	if pt.Status != store.TaskLanded {
		t.Fatalf("parent = %s, want landed\n%s", pt.Status, out)
	}
	found := false
	for _, l := range res.Landed {
		found = found || l.TaskID == p
	}
	if !found {
		t.Errorf("landed = %+v, want %s", res.Landed, p)
	}
	docs := e.mpHookDocs(t, c)
	if len(docs) != 1 {
		t.Fatalf("%d hook documents for %s, want 1\n%s", len(docs), c, out)
	}
	if docs[0]["base_branch"] != "main" || docs[0]["previous_base"] != "review/"+p {
		t.Errorf("hook document base_branch = %v, previous_base = %v; want main, review/%s", docs[0]["base_branch"], docs[0]["previous_base"], p)
	}
	if _, ok := docs[0]["parent_task_id"]; ok {
		t.Errorf("hook document still names a parent: %v", docs[0]["parent_task_id"])
	}
	if ct, _ := e.o.Store.GetTask(ctx, c); ct.Status != store.TaskPublished {
		t.Errorf("child = %s, want published (blocked: %+v)", ct.Status, res.Blocked)
	}
	main := git(t, e.bare, "rev-parse", "refs/heads/main")
	if got := git(t, e.bare, "rev-parse", "refs/heads/review/"+c+"^"); got != main {
		t.Errorf("review/%s sits on %s, want the remote main %s", c, got, main)
	}
	if !strings.Contains(out, c+": retargeted to main: review/"+p+" was merged") {
		t.Errorf("log lacks the retarget line:\n%s", out)
	}
	// The publish pushed onto main; the next sync moves the local branch there too.
	_, again := e.smSync(t)
	ct, _ := e.o.Store.GetTask(ctx, c)
	br, _ := e.o.Store.GetBranch(ctx, c)
	if ct.Status != store.TaskPublished || br.Base != "main" {
		t.Errorf("child after the next sync = %s on %s, want published on main\n%s", ct.Status, br.Base, again)
	}
	if docs := e.mpHookDocs(t, c); len(docs) > 0 && docs[len(docs)-1]["base_branch"] != "main" {
		t.Errorf("last hook document of %s targets %v, want main", c, docs[len(docs)-1]["base_branch"])
	}
}

func TestSyncLandsMergedParentBeforePublishingChild(t *testing.T) {
	t.Parallel()
	e := mpSetup(t, mpMergeParent)
	p := e.ids["p"]
	parentTip := git(t, e.bare, "rev-parse", "refs/heads/review/"+p)

	res, out := e.smSync(t)
	e.mpChildOnBase(t, res, out)
	if got := git(t, e.bare, "rev-parse", "refs/heads/review/"+p); got != parentTip {
		t.Errorf("review/%s moved from %s to %s", p, parentTip, got)
	}
}

func TestSyncTargetsBaseWhenParentBranchDeleted(t *testing.T) {
	t.Parallel()
	e := mpSetup(t, func(e *smEnv) string { return mpMergeParent(e) + "\ngit push -q origin :review/" + e.ids["p"] })
	p := e.ids["p"]

	res, out := e.smSync(t)
	e.mpChildOnBase(t, res, out)
	if e.smRemoteHas(t, "review/"+p) {
		t.Errorf("review/%s is on the remote again", p)
	}
}

func TestSyncRefusesWhenParentBranchStateUnknown(t *testing.T) {
	t.Parallel()
	e := mpSetup(t, func(e *smEnv) string { return "mv '" + e.bare + "' '" + e.bare + ".gone'" })
	gone := e.bare + ".gone"
	ctx := context.Background()
	p, c := e.ids["p"], e.ids["c"]
	before, _ := e.o.Store.GetBranch(ctx, c)
	runs := hookOrderRuns(t, e.o, c)

	e.out.Reset()
	_, err := Sync(ctx, e.o)
	if err == nil {
		t.Fatalf("sync succeeded, want an error\n%s", e.out.String())
	}
	for _, want := range []string{c + " was not published", "review/" + p, "cannot be told", "run `mill sync` again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if docs := e.mpHookDocs(t, c); len(docs) != 0 {
		t.Errorf("the hook ran %d times: %v", len(docs), docs)
	}
	if n := hookOrderRuns(t, e.o, c); n != runs {
		t.Errorf("hook-run events of %s: %d, want %d", c, n, runs)
	}
	if got := git(t, gone, "rev-parse", "refs/heads/review/"+c); got != before.PublishedSHA {
		t.Errorf("review/%s = %s, want it still at %s", c, got, before.PublishedSHA)
	}
	if tk, _ := e.o.Store.GetTask(ctx, c); tk.Status != store.TaskPublished {
		t.Errorf("child = %s (%q), want published", tk.Status, tk.Reason)
	}
	if pt, _ := e.o.Store.GetTask(ctx, p); pt.Status != store.TaskPublished {
		t.Errorf("parent = %s, want published", pt.Status)
	}
}
