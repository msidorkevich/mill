package keeper

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

const frlID = "g2/c"

// frlOwnFan is fan.txt as c's own commit leaves it: c changes the second line, a the last.
const frlOwnFan = "one\ntwo c\nthree\nfour\nfive a\n"

// frlFanIn is a second goal on top of setup's repo: tasks a, x and b off main, and c depending
// on all three, stacked on b (the deepest, listed last). b landed, then c was restacked onto
// main's tip (oldTip): a and x merged (aMerge is the merge of a), c's own commit on top.
// a was published, then merged on the remote (newTip) and recorded landed without a landing
// commit, so c's head still carries a's pre-landing merge onto the old base. x has not landed,
// so c is still restacked from all its dependencies.
type frlFanIn struct {
	*env
	cWT            string
	oldTip, newTip string
	aMerge, cHead  string
}

// frlVerdict records a finished attempt and a passing verdict at head for task id.
func frlVerdict(t *testing.T, s *store.Store, id, head string) {
	t.Helper()
	ctx := context.Background()
	aid, err := s.StartAttempt(ctx, id, 1, "implementer")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(ctx, aid, "ok", budget.Usage{}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, "task-verdict", "g2", id, map[string]any{"attempt": 1, "head": head,
		"verdict": map[string]any{"verdict": "pass", "summary": "fine", "findings": []any{}}}); err != nil {
		t.Fatal(err)
	}
}

func frlSetup(t *testing.T) *frlFanIn {
	t.Helper()
	e := setup(t, "true", runner.Script{})
	ctx := context.Background()
	s := e.o.Store
	base := writeCommit(t, e.root, "fan.txt", fanOriginal, "add fan.txt")
	git(t, e.root, "push", "-q", "origin", "main")

	spec := func(id string, deps ...string) taskspec.Spec {
		return taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: "write " + id,
			Acceptance: []string{"ok"}, Owns: []string{}, Size: "S", DependsOn: deps}
	}
	pl := plan.Plan{Goal: "fan", Tasks: []taskspec.Spec{spec("a"), spec("x"), spec("b"), spec("c", "a", "x", "b")}}
	raw, _ := json.Marshal(pl)
	g, err := s.CreateGoal(ctx, "fan", raw)
	if err != nil {
		t.Fatal(err)
	}
	if g.ID != "g2" {
		t.Fatalf("goal id = %s, want g2", g.ID)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}

	dep := func(id, name, content string) (string, string) {
		wt := filepath.Join(t.TempDir(), id)
		branch := "mill/g2/" + id
		git(t, e.root, "worktree", "add", "-q", "-b", branch, wt, base)
		head := writeCommit(t, wt, name, content, "work on "+id)
		if err := s.SaveBranch(ctx, store.Branch{TaskID: "g2/" + id, Name: branch, Base: "main", BaseSHA: base,
			StartSHA: base, HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, s, "g2/"+id, store.TaskVerified)
		return branch, head
	}
	aBranch, aHead := dep("a", "fan.txt", "one\ntwo\nthree\nfour\nfive a\n")
	xBranch, _ := dep("x", "x.txt", "x\n")
	bBranch, _ := dep("b", "b.txt", "b\n")

	// b lands on the remote.
	git(t, e.root, "merge", "-q", "--no-ff", "-m", "land b", bBranch)
	oldTip := git(t, e.root, "rev-parse", "HEAD")
	git(t, e.root, "push", "-q", "origin", "main")
	storetest.SetStatus(t, s, "g2/b", store.TaskLanded)

	// a is published.
	frlVerdict(t, s, "g2/a", aHead)
	if _, err := publish.Publish(ctx, publish.Options{Store: s, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: "g2/a"}); err != nil {
		t.Fatalf("publish g2/a: %v", err)
	}

	// c sits on the base with a and x merged, as its restack after b landed left it.
	f := &frlFanIn{env: e, cWT: filepath.Join(t.TempDir(), "c"), oldTip: oldTip}
	git(t, e.root, "worktree", "add", "-q", "-b", "mill/g2/c", f.cWT, oldTip)
	git(t, f.cWT, "merge", "-q", "--no-ff", "-m", "mill: merge mill/g2/a (dependency g2/a) into mill/g2/c", aBranch)
	f.aMerge = git(t, f.cWT, "rev-parse", "HEAD")
	git(t, f.cWT, "merge", "-q", "--no-ff", "-m", "mill: merge mill/g2/x (dependency g2/x) into mill/g2/c", xBranch)
	start := git(t, f.cWT, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(f.cWT, "c.txt"), []byte("c\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, f.cWT, "add", "c.txt")
	f.cHead = writeCommit(t, f.cWT, "fan.txt", frlOwnFan, "work on c")
	if err := s.SaveBranch(ctx, store.Branch{TaskID: frlID, Name: "mill/g2/c", Base: "main", BaseSHA: oldTip,
		StartSHA: start, HeadSHA: f.cHead, GateSHA: f.cHead, Worktree: f.cWT}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, frlID, store.TaskVerified)
	frlVerdict(t, s, frlID, f.cHead)

	// a is merged on the remote and recorded landed; the landing names no commit.
	git(t, e.root, "merge", "-q", "--no-ff", "-m", "land a", aBranch)
	f.newTip = git(t, e.root, "rev-parse", "HEAD")
	git(t, e.root, "push", "-q", "origin", "main")
	storetest.SetStatus(t, s, "g2/a", store.TaskLanded)
	if _, err := s.AppendEvent(ctx, "task-landed", "g2", "g2/a", map[string]string{"method": "merge"}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *frlFanIn) frlIsAncestor(t *testing.T, a, b string) bool {
	t.Helper()
	return (&fanIn{env: f.env}).isAncestor(t, a, b)
}

// frlNetChangeTree is the tree of c's net change on the new base tip: the unlanded x merged,
// then c's own change.
func (f *frlFanIn) frlNetChangeTree(t *testing.T) string {
	t.Helper()
	wt := filepath.Join(t.TempDir(), "net")
	git(t, f.root, "worktree", "add", "-q", "--detach", wt, f.newTip)
	for name, content := range map[string]string{"x.txt": "x\n", "c.txt": "c\n", "fan.txt": frlOwnFan} {
		if err := os.WriteFile(filepath.Join(wt, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, wt, "add", "x.txt", "c.txt", "fan.txt")
	return git(t, wt, "write-tree")
}

func TestFanInRestacksAfterCarriedDependencyLands(t *testing.T) {
	t.Parallel()
	f := frlSetup(t)
	ctx := context.Background()
	if !f.frlIsAncestor(t, f.aMerge, f.cHead) || f.frlIsAncestor(t, f.newTip, f.cHead) {
		t.Fatal("fixture: c's head should carry a's merge onto the old base")
	}

	res := f.pass(t)
	want := frlID + ": a dependency landed; restacking onto origin/main (" + f.newTip[:8] + ")"
	if !strings.Contains(f.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, f.out)
	}
	if reason := fanInSkipReason(res, frlID); reason != "" {
		t.Fatalf("%s skipped: %s\n%s", frlID, reason, f.out)
	}
	if len(res.Rebased) != 1 || res.Rebased[0].TaskID != frlID || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, f.out)
	}
	br, err := f.o.Store.GetBranch(ctx, frlID)
	if err != nil {
		t.Fatal(err)
	}
	if br.HeadSHA == f.cHead || br.Base != "main" || br.BaseSHA != f.newTip {
		t.Fatalf("branch = %+v, want it restacked onto %s", br, f.newTip)
	}
	if !f.frlIsAncestor(t, f.newTip, br.HeadSHA) {
		t.Fatalf("head %s does not descend from the remote base tip %s", br.HeadSHA, f.newTip)
	}
	if f.frlIsAncestor(t, f.aMerge, br.HeadSHA) {
		t.Fatalf("head %s still contains a's pre-landing merge %s", br.HeadSHA, f.aMerge)
	}
	if got, want := git(t, f.root, "rev-parse", br.HeadSHA+"^{tree}"), f.frlNetChangeTree(t); got != want {
		t.Fatalf("head tree = %s, want the net-change tree %s", got, want)
	}
}

func TestFanInRestackedAfterDependencyLandedIsSkippedNextPass(t *testing.T) {
	t.Parallel()
	f := frlSetup(t)
	ctx := context.Background()
	if res := f.pass(t); len(res.Rebased) != 1 || res.Rebased[0].TaskID != frlID {
		t.Fatalf("first pass result = %+v\n%s", res, f.out)
	}
	restacked, err := f.o.Store.GetBranch(ctx, frlID)
	if err != nil {
		t.Fatal(err)
	}

	// The restack already saw the landing: the dependencies have not moved since.
	res := f.pass(t)
	const want = "fan-in task: its dependencies have not moved since its last restack"
	if got := fanInSkipReason(res, frlID); got != want {
		t.Fatalf("skip reason = %q, want %q\nresult = %+v\n%s", got, want, res, f.out)
	}
	if len(res.Rebased) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("second pass result = %+v\n%s", res, f.out)
	}
	if br, err := f.o.Store.GetBranch(ctx, frlID); err != nil || br.HeadSHA != restacked.HeadSHA || br.BaseSHA != restacked.BaseSHA {
		t.Fatalf("branch = %+v (%v), want it left at %+v", br, err, restacked)
	}
}
