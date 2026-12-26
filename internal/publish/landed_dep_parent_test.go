package publish

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// landedDepStack is a goal whose task c is stacked on p, published on review/p from main
// before d landed in main at landed. c's branch was made from p's head with main (holding d's
// change, config.txt) merged in, so c's own change does not carry config.txt.
type landedDepStack struct {
	o              Options
	p, c           store.Branch
	d              string // the landed dependency's task id ("" when c does not depend on it)
	landed         string // the main commit d landed in
	pWT, cWT, bare string
}

func newLandedDepStack(t *testing.T, cDependsOnD bool) *landedDepStack {
	t.Helper()
	o, bare, _ := fixture(t)
	o.Cfg.PublishStacked = true // children publish stacked on their parent's review
	ctx := context.Background()
	s, root := o.Store, o.Paths.Root
	base := git(t, root, "rev-parse", "HEAD")
	cDeps := []string{"p"}
	if cDependsOnD {
		cDeps = []string{"d", "p"}
	}
	pl := plan.Plan{Goal: "landed dep", Tasks: []taskspec.Spec{
		{ID: "d", Title: "Task d", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"},
		{ID: "p", Title: "Task p", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"},
		{ID: "c", Title: "Task c", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S", DependsOn: cDeps},
	}}
	raw, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	g, err := s.CreateGoal(ctx, "landed dep", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	f := &landedDepStack{o: o, bare: bare}
	if cDependsOnD {
		f.d = g.ID + "/d"
	}

	// p is made from main and published on it before d lands.
	f.pWT = filepath.Join(t.TempDir(), "p")
	git(t, root, "worktree", "add", "-q", "-b", "mill/"+g.ID+"/p", f.pWT, base)
	pHead := ldCommit(t, f.pWT, "p.txt")
	f.p = store.Branch{TaskID: g.ID + "/p", Name: "mill/" + g.ID + "/p", Base: "main", BaseSHA: base, StartSHA: base, HeadSHA: pHead, GateSHA: pHead, Worktree: f.pWT}
	ldVerified(t, s, f.p)
	f.o.TaskID = f.p.TaskID
	if _, err := Publish(ctx, f.o); err != nil {
		t.Fatalf("publish p: %v", err)
	}

	// d lands in main.
	f.landed = ldCommit(t, root, "config.txt")
	git(t, root, "push", "-q", "origin", "main")
	storetest.SetStatus(t, s, g.ID+"/d", store.TaskLanded)
	if _, err := s.AppendEvent(ctx, "task-landed", g.ID, g.ID+"/d", map[string]string{"method": "patch", "commit": f.landed}); err != nil {
		t.Fatal(err)
	}

	// c is made from p's head with main merged in, so its start holds config.txt.
	f.cWT = filepath.Join(t.TempDir(), "c")
	git(t, root, "worktree", "add", "-q", "-b", "mill/"+g.ID+"/c", f.cWT, pHead)
	git(t, f.cWT, "merge", "-q", "--no-edit", f.landed)
	start := git(t, f.cWT, "rev-parse", "HEAD")
	cHead := ldCommit(t, f.cWT, "c.txt")
	f.c = store.Branch{TaskID: g.ID + "/c", Name: "mill/" + g.ID + "/c", Base: f.p.Name, BaseSHA: pHead, StartSHA: start, HeadSHA: cHead, GateSHA: cHead, Worktree: f.cWT}
	ldVerified(t, s, f.c)
	f.o.TaskID = f.c.TaskID
	return f
}

func ldCommit(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", name)
	git(t, dir, "commit", "-q", "-m", "work on "+name)
	return git(t, dir, "rev-parse", "HEAD")
}

func ldVerified(t *testing.T, s *store.Store, br store.Branch) {
	t.Helper()
	ctx := context.Background()
	if err := s.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, "task-verdict", "", br.TaskID, map[string]any{"verdict": prompt.VerifierOutput{Verdict: "pass", Summary: "fine"}}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, br.TaskID, store.TaskVerified)
}

// restackParent moves p onto main (holding d's landed commit), publishes it again, and
// restacks c onto p's new head.
func (f *landedDepStack) restackParent(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	git(t, f.pWT, "rebase", "-q", f.landed)
	pHead := git(t, f.pWT, "rev-parse", "HEAD")
	f.p.BaseSHA, f.p.StartSHA, f.p.HeadSHA, f.p.GateSHA = f.landed, f.landed, pHead, pHead
	pub, err := f.o.Store.GetBranch(ctx, f.p.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	f.p.PublishedRef, f.p.PublishedSHA = pub.PublishedRef, pub.PublishedSHA
	if err := f.o.Store.SaveBranch(ctx, f.p); err != nil {
		t.Fatal(err)
	}
	po := f.o
	po.TaskID = f.p.TaskID
	res, err := Publish(ctx, po)
	if err != nil || res.Parent != f.landed {
		t.Fatalf("re-publish p onto main = %+v, %v; want parent %s", res, err, f.landed)
	}

	git(t, f.cWT, "reset", "-q", "--hard", pHead)
	cHead := ldCommit(t, f.cWT, "c.txt")
	f.c.BaseSHA, f.c.StartSHA, f.c.HeadSHA, f.c.GateSHA = pHead, pHead, cHead, cHead
	if err := f.o.Store.SaveBranch(ctx, f.c); err != nil {
		t.Fatal(err)
	}
}

func (f *landedDepStack) remoteHas(t *testing.T, ref string) bool {
	t.Helper()
	_, err := gitx.RevParse(context.Background(), f.bare, "refs/heads/"+ref)
	return err == nil
}

func TestPublishRefusesLandedDepMissingFromUnlandedParent(t *testing.T) {
	t.Parallel()
	f := newLandedDepStack(t, true)
	ctx := context.Background()

	_, err := Publish(ctx, f.o)
	parent, ok := RestackParentRefusal(err)
	if !ok || parent != f.p.TaskID {
		t.Fatalf("publish of c = %v, want a refusal to restack parent %s", err, f.p.TaskID)
	}
	if RestackRefusal(err) {
		t.Errorf("refusal %v is marked as a restack of the task itself", err)
	}
	if _, ok := ParentRefusal(err); !ok {
		t.Errorf("refusal %v is not a dependency refusal, so the approval queue would block the task", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, f.d) || !strings.Contains(msg, f.p.TaskID) || !strings.Contains(msg, "restacked onto main") {
		t.Errorf("refusal %q must name dependency %s, parent %s and say to restack the parent onto main", msg, f.d, f.p.TaskID)
	}
	if f.remoteHas(t, "review/"+f.c.TaskID) {
		t.Error("refused publish pushed review/" + f.c.TaskID)
	}
	tk, err := f.o.Store.GetTask(ctx, f.c.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskVerified {
		t.Errorf("c is %s after the refusal, want verified", tk.Status)
	}
	if _, err := PublishTree(ctx, f.o); err == nil {
		t.Error("PublishTree built a tree that Publish refuses")
	}
}

func TestPublishLandedDepAfterParentRestackedPublishesGatedTree(t *testing.T) {
	t.Parallel()
	f := newLandedDepStack(t, true)
	ctx := context.Background()
	f.restackParent(t)

	evsBefore, err := f.o.Store.TaskEvents(ctx, f.c.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := PublishTree(ctx, f.o)
	if err != nil {
		t.Fatalf("PublishTree of c = %v", err)
	}
	evsAfter, err := f.o.Store.TaskEvents(ctx, f.c.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(evsAfter) != len(evsBefore) {
		t.Errorf("PublishTree recorded %d events", len(evsAfter)-len(evsBefore))
	}
	if f.remoteHas(t, "review/"+f.c.TaskID) {
		t.Error("PublishTree pushed review/" + f.c.TaskID)
	}

	res, err := Publish(ctx, f.o)
	if err != nil {
		t.Fatalf("publish of c after p is restacked = %v", err)
	}
	pub := git(t, f.o.Paths.Root, "rev-parse", "refs/remotes/origin/review/"+f.p.TaskID)
	if res.Parent != pub || git(t, f.bare, "rev-parse", "refs/heads/review/"+f.c.TaskID) != res.SHA {
		t.Errorf("result = %+v, want c pushed on review/%s at %s", res, f.p.TaskID, pub)
	}
	pubTree := git(t, f.o.Paths.Root, "rev-parse", res.SHA+"^{tree}")
	if pubTree != tree {
		t.Errorf("published tree %s, PublishTree returned %s", pubTree, tree)
	}
	diff := git(t, f.o.Paths.Root, "diff", "--name-only", f.c.HeadSHA, res.SHA)
	for _, p := range strings.Fields(diff) {
		if p != "p.txt" {
			t.Errorf("published tree differs from the gated head in %s, outside the parent's own change", p)
		}
	}
	if out := git(t, f.o.Paths.Root, "show", res.SHA+":config.txt"); out != "config.txt" {
		t.Errorf("published commit has config.txt = %q", out)
	}
}

func TestPublishRefusesTreeDifferingFromGatedHeadOutsideParentPaths(t *testing.T) {
	t.Parallel()
	f := newLandedDepStack(t, false)
	ctx := context.Background()

	_, err := Publish(ctx, f.o)
	var re *RefusedError
	if !errors.As(err, &re) || re.Rule != ruleOwnPaths {
		t.Fatalf("publish of c = %v, want a refusal by the path rule", err)
	}
	if !strings.Contains(re.Msg, "config.txt") || strings.Contains(re.Msg, "p.txt") || strings.Contains(re.Msg, "c.txt") {
		t.Errorf("refusal %q must list config.txt only", re.Msg)
	}
	if f.remoteHas(t, "review/"+f.c.TaskID) {
		t.Error("refused publish pushed review/" + f.c.TaskID)
	}
	if _, err := PublishTree(ctx, f.o); !errors.As(err, &re) || re.Rule != ruleOwnPaths {
		t.Errorf("PublishTree of c = %v, want the same refusal", err)
	}
}
