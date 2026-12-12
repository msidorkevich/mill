package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

// emptyStackEnv is smSetup's stack p <- c <- d with c empty (its commit is undone), p published,
// c and d approved, clean_on_land = "all" and hooks that record their documents in dir.
type emptyStackEnv struct {
	*smEnv
	dir string
}

func emptyStackSetup(t *testing.T) *emptyStackEnv {
	t.Helper()
	ctx := context.Background()
	e := &emptyStackEnv{smEnv: smSetup(t), dir: t.TempDir()}
	s := e.o.Store
	e.o.DrainQueue = true
	e.o.MergeRecheckInterval = -1
	e.o.Cfg.Publish, e.o.Cfg.CleanOnLand = "manual", "all"
	e.o.Cfg.OnPublish, e.o.Cfg.OnUpdate = "cat >> '"+e.dir+"/publish'", "cat >> '"+e.dir+"/update'"

	c, d := e.branch(t, "c"), e.branch(t, "d")
	git(t, c.Worktree, "rm", "-q", "c.txt")
	git(t, c.Worktree, "commit", "-q", "-m", "undo c")
	c.HeadSHA = git(t, c.Worktree, "rev-parse", "HEAD")
	c.GateSHA = c.HeadSHA
	git(t, d.Worktree, "rebase", "-q", c.Name)
	d.BaseSHA, d.StartSHA, d.HeadSHA = c.HeadSHA, c.HeadSHA, git(t, d.Worktree, "rev-parse", "HEAD")
	d.GateSHA = d.HeadSHA
	for _, br := range []store.Branch{c, d} {
		if err := s.SaveBranch(ctx, br); err != nil {
			t.Fatal(err)
		}
		if err := s.ApproveTask(ctx, br.TaskID, 0); err != nil {
			t.Fatal(err)
		}
	}
	e.smPublish(t, "p")
	return e
}

func (e *emptyStackEnv) branch(t *testing.T, l string) store.Branch {
	t.Helper()
	br, err := e.o.Store.GetBranch(context.Background(), e.ids[l])
	if err != nil {
		t.Fatal(err)
	}
	return br
}

func (e *emptyStackEnv) sync(t *testing.T) Result {
	t.Helper()
	res, err := Sync(context.Background(), e.o)
	if err != nil {
		t.Fatalf("sync: %v\n%s", err, e.out)
	}
	if len(res.Blocked) > 0 {
		t.Fatalf("sync blocked %+v\n%s", res.Blocked, e.out)
	}
	return res
}

func (e *emptyStackEnv) want(t *testing.T, l, status, onto string) {
	t.Helper()
	tk, err := e.o.Store.GetTask(context.Background(), e.ids[l])
	if err != nil {
		t.Fatal(err)
	}
	if br := e.branch(t, l); tk.Status != status || br.PublishedOnto != onto {
		t.Fatalf("%s is %s (%s) published onto %q, want %s onto %q\n%s", l, tk.Status, tk.Reason, br.PublishedOnto, status, onto, e.out)
	}
}

// commit adds a file to the branch of local task l and records its new head as gated.
func (e *emptyStackEnv) commit(t *testing.T, l, file string) {
	t.Helper()
	br := e.branch(t, l)
	br.HeadSHA = writeCommit(t, br.Worktree, file, "more work on "+l)
	br.GateSHA = br.HeadSHA
	if err := e.o.Store.SaveBranch(context.Background(), br); err != nil {
		t.Fatal(err)
	}
}

// docs returns the documents the hook of event got for local task l.
func (e *emptyStackEnv) docs(t *testing.T, event, l string) []hook.Document {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.dir, event))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []hook.Document
	for dec := json.NewDecoder(bytes.NewReader(b)); ; {
		var d hook.Document
		if err := dec.Decode(&d); errors.Is(err, io.EOF) {
			return out
		} else if err != nil {
			t.Fatal(err)
		}
		if d.TaskID == e.ids[l] {
			out = append(out, d)
		}
	}
}

// publishChild syncs until d is published on review/p and checks it.
func (e *emptyStackEnv) publishChild(t *testing.T) {
	t.Helper()
	res := e.sync(t)
	reviewP := "review/" + e.ids["p"]
	e.want(t, "c", store.TaskVerified, "")
	e.want(t, "d", store.TaskPublished, reviewP)
	if len(res.Queue.Waiting) != 1 || res.Queue.Waiting[0].TaskID != e.ids["c"] ||
		res.Queue.Waiting[0].Reason != "lands when "+e.ids["p"]+" lands: it has no net change" {
		t.Errorf("waiting = %+v", res.Queue.Waiting)
	}
	docs := e.docs(t, "publish", "d")
	if len(docs) != 1 {
		t.Fatalf("on_publish ran %d times for d, want once", len(docs))
	}
	doc := docs[0]
	if doc.ParentTaskID != e.ids["p"] || doc.ParentReviewBranch != reviewP || doc.BaseBranch != reviewP || doc.StackPosition != 2 {
		t.Errorf("on_publish document of d = %+v, want %s as its parent", doc, reviewP)
	}
	if len(doc.MergeFirst) != 1 || doc.MergeFirst[0].ReviewBranch != reviewP {
		t.Errorf("merge_first = %+v, want %s", doc.MergeFirst, reviewP)
	}
}

func TestEmptyStackLandsAfterItsParentAndItsChildMovesOntoTheBase(t *testing.T) {
	t.Parallel()
	e := emptyStackSetup(t)
	e.publishChild(t)
	reviewP := "review/" + e.ids["p"]
	sha := e.branch(t, "d").PublishedSHA

	e.sync(t) // nothing changed: d stays where it is
	e.want(t, "d", store.TaskPublished, reviewP)
	if got := e.branch(t, "d"); got.PublishedSHA != sha || got.Base == "main" {
		t.Errorf("an idle sync moved d: published %s -> %s, base %s", sha, got.PublishedSHA, got.Base)
	}

	git(t, e.forge, "fetch", "-q", "origin")
	git(t, e.forge, "checkout", "-q", "-B", "main", "origin/main")
	git(t, e.forge, "merge", "-q", "--squash", "origin/"+reviewP)
	git(t, e.forge, "commit", "-q", "-m", "p squashed")
	git(t, e.forge, "push", "-q", "origin", "main")

	e.sync(t)
	e.want(t, "p", store.TaskLanded, "main")
	e.want(t, "c", store.TaskLanded, "")
	e.want(t, "d", store.TaskPublished, reviewP)
	if !e.smRemoteHas(t, reviewP) {
		t.Errorf("%s was deleted while the review of d targets it", reviewP)
	}

	e.sync(t)
	e.want(t, "d", store.TaskPublished, "main")
	d := e.branch(t, "d")
	if d.Base != "main" {
		t.Errorf("d's base is %s, want main", d.Base)
	}
	if got := git(t, e.o.Paths.Root, "diff", "--name-only", "origin/main", "mill/"+e.ids["d"]); got != "d.txt" {
		t.Errorf("d's branch changes %q on main, want its own d.txt", got)
	}
	// d already contains main (through c's empty restacked commit), so the restack engine
	// leaves it as it is: no commit on it past main may change anything but d.txt.
	if got := git(t, e.o.Paths.Root, "log", "--format=%h", "origin/main..mill/"+e.ids["d"], "--", ":!d.txt"); got != "" {
		t.Errorf("d's branch has commits on main that change more than d.txt: %s", got)
	}
	files := git(t, e.o.Paths.Root, "ls-tree", "--name-only", d.PublishedSHA)
	if !strings.Contains(files, "p.txt") || !strings.Contains(files, "d.txt") {
		t.Errorf("d's published commit holds %q, want p.txt and d.txt", files)
	}
	if n := len(e.docs(t, "publish", "d")); n != 1 {
		t.Errorf("on_publish ran %d times for d, want once", n)
	}
	up := e.docs(t, "update", "d")
	if len(up) == 0 || up[len(up)-1].BaseBranch != "main" || up[len(up)-1].PreviousBase != reviewP {
		t.Errorf("on_update documents of d = %+v, want the last from %s to main", up, reviewP)
	}
	if e.smRemoteHas(t, reviewP) {
		t.Errorf("%s is still on the remote after d left it", reviewP)
	}
}

func TestEmptyStackChildMovesOntoItsParentOnceThatHasAChange(t *testing.T) {
	t.Parallel()
	e := emptyStackSetup(t)
	e.publishChild(t)
	reviewP, reviewC := "review/"+e.ids["p"], "review/"+e.ids["c"]

	// p changes: c is restacked and still empty, so d follows onto p's new commit.
	e.commit(t, "p", "p2.txt")
	pub := e.smPublish(t, "p")
	e.sync(t)
	e.want(t, "c", store.TaskVerified, "")
	e.want(t, "d", store.TaskPublished, reviewP)
	if got := git(t, e.o.Paths.Root, "rev-parse", e.branch(t, "d").PublishedSHA+"^"); got != pub.SHA {
		t.Errorf("d is published on %s, want p's new commit %s\n%s", got, pub.SHA, e.out)
	}

	// p changes again and c's work adapts to it: c has a change of its own now.
	e.commit(t, "p", "p3.txt")
	e.smPublish(t, "p")
	c := e.branch(t, "c")
	git(t, c.Worktree, "merge", "-q", "--no-edit", "mill/"+e.ids["p"])
	p := e.branch(t, "p")
	c.BaseSHA, c.StartSHA = p.HeadSHA, p.HeadSHA
	if err := e.o.Store.SaveBranch(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	e.commit(t, "c", "c2.txt")
	e.sync(t)
	e.want(t, "c", store.TaskPublished, reviewP)
	e.sync(t)
	e.want(t, "d", store.TaskPublished, reviewC)
	if got, want := git(t, e.o.Paths.Root, "rev-parse", e.branch(t, "d").PublishedSHA+"^"), e.branch(t, "c").PublishedSHA; got != want {
		t.Errorf("d is published on %s, want c's commit %s", got, want)
	}
	if n := len(e.docs(t, "publish", "d")); n != 1 {
		t.Errorf("on_publish ran %d times for d, want once", n)
	}
}
