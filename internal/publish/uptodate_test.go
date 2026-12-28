package publish

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// utdPublished is task t1 published on main, then main moved on to utdNewBase and the task
// recorded as restacked onto it while its head still sits on the old base.
type utdPublished struct {
	o       Options
	br      store.Branch // as recorded, with PublishedSHA
	oldBase string
	newBase string
}

func newUtdPublished(t *testing.T) *utdPublished {
	t.Helper()
	ctx := context.Background()
	o, _, br := fixture(t)
	root := o.Paths.Root
	o.TaskID = br.TaskID
	if _, err := Publish(ctx, o); err != nil {
		t.Fatalf("publish: %v", err)
	}
	pub, err := o.Store.GetBranch(ctx, br.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	ldCommit(t, root, "other.txt")
	git(t, root, "push", "-q", "origin", "main")
	git(t, root, "fetch", "-q", "origin")
	newBase := git(t, root, "rev-parse", "HEAD")
	return &utdPublished{o: o, br: pub, oldBase: br.BaseSHA, newBase: newBase}
}

// restack records the task as based on the new base, without rebasing its head.
func (f *utdPublished) restack(t *testing.T) {
	t.Helper()
	f.br.BaseSHA = f.newBase
	if err := f.o.Store.SaveBranch(context.Background(), f.br); err != nil {
		t.Fatal(err)
	}
}

func (f *utdPublished) task(t *testing.T) store.Task {
	t.Helper()
	tk, err := f.o.Store.GetTask(context.Background(), f.br.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func TestPublishedUpToDateWhenHeadDiffersButNetChangeMatches(t *testing.T) {
	t.Parallel()
	f := newUtdPublished(t)
	ctx := context.Background()
	f.restack(t)
	if _, err := Publish(ctx, f.o); err != nil {
		t.Fatalf("republish on the new base: %v", err)
	}
	f.br, _ = f.o.Store.GetBranch(ctx, f.br.TaskID)
	root := f.o.Paths.Root
	if git(t, root, "rev-parse", f.br.PublishedSHA+"^") != f.newBase {
		t.Fatalf("fixture: published commit is not on the new base")
	}
	if git(t, root, "rev-parse", f.br.PublishedSHA+"^{tree}") == git(t, root, "rev-parse", f.br.HeadSHA+"^{tree}") {
		t.Fatal("fixture: head tree equals the published tree")
	}
	ok, err := PublishedUpToDate(ctx, f.o, f.task(t), f.br)
	if err != nil || !ok {
		t.Fatalf("PublishedUpToDate = %v, %v; want true", ok, err)
	}
}

func TestPublishedUpToDateFalseWithNewOwnChange(t *testing.T) {
	t.Parallel()
	f := newUtdPublished(t)
	ctx := context.Background()
	f.restack(t)
	if _, err := Publish(ctx, f.o); err != nil {
		t.Fatalf("republish: %v", err)
	}
	f.br, _ = f.o.Store.GetBranch(ctx, f.br.TaskID)
	head := ldCommit(t, f.br.Worktree, "more.txt")
	f.br.HeadSHA, f.br.GateSHA = head, head
	if err := f.o.Store.SaveBranch(ctx, f.br); err != nil {
		t.Fatal(err)
	}
	ok, err := PublishedUpToDate(ctx, f.o, f.task(t), f.br)
	if err != nil || ok {
		t.Fatalf("PublishedUpToDate = %v, %v; want false", ok, err)
	}
}

func TestPublishedUpToDateFalseOnOlderBaseTip(t *testing.T) {
	t.Parallel()
	f := newUtdPublished(t)
	f.restack(t) // the published commit is still on the old base
	ok, err := PublishedUpToDate(context.Background(), f.o, f.task(t), f.br)
	if err != nil || ok {
		t.Fatalf("PublishedUpToDate = %v, %v; want false", ok, err)
	}
}

func TestPublishedUpToDateErrorsWhenPublishedCommitUnreadable(t *testing.T) {
	t.Parallel()
	f := newUtdPublished(t)
	f.br.PublishedSHA = strings.Repeat("1", 40)
	ok, err := PublishedUpToDate(context.Background(), f.o, f.task(t), f.br)
	if err == nil || ok {
		t.Fatalf("PublishedUpToDate = %v, %v; want false and an error", ok, err)
	}
	if !strings.Contains(err.Error(), "published commit") {
		t.Errorf("error %q does not name the published commit", err)
	}
}

// utdFanIn is a fan-in task f of goal utd, depending on a and b, which both landed in main.
// f's branch was made from the old base with a's branch merged in, and that merge is still in
// its head; a then landed in main as its own commit on top of b's, at newBase.
type utdFanIn struct {
	o       Options
	br      store.Branch
	oldBase string
	newBase string
}

func newUtdFanIn(t *testing.T) *utdFanIn {
	t.Helper()
	ctx := context.Background()
	o, _, _ := fixture(t)
	s, root := o.Store, o.Paths.Root
	oldBase := git(t, root, "rev-parse", "HEAD")
	pl := plan.Plan{Goal: "utd fan-in", Tasks: []taskspec.Spec{
		{ID: "a", Title: "Task a", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"},
		{ID: "b", Title: "Task b", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"},
		{ID: "f", Title: "Task f", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S", DependsOn: []string{"a", "b"}},
	}}
	raw, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	g, err := s.CreateGoal(ctx, "utd fan-in", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}

	// a's branch, made from the old base.
	aWT := filepath.Join(t.TempDir(), "a")
	git(t, root, "worktree", "add", "-q", "-b", "mill/"+g.ID+"/a", aWT, oldBase)
	aHead := ldCommit(t, aWT, "a.txt")

	// b lands in main.
	ldCommit(t, root, "b.txt")
	storetest.SetStatus(t, s, g.ID+"/b", store.TaskLanded)

	// f is made from the old base with a's branch merged in, then gets its own change.
	fWT := filepath.Join(t.TempDir(), "f")
	git(t, root, "worktree", "add", "-q", "-b", "mill/"+g.ID+"/f", fWT, oldBase)
	git(t, fWT, "merge", "-q", "--no-ff", "--no-edit", aHead)
	start := git(t, fWT, "rev-parse", "HEAD")
	head := ldCommit(t, fWT, "f.txt")

	// a lands in main as its own commit, on top of b's.
	newBase := ldCommit(t, root, "a.txt")
	git(t, root, "push", "-q", "origin", "main")
	git(t, root, "fetch", "-q", "origin")
	storetest.SetStatus(t, s, g.ID+"/a", store.TaskLanded)

	br := store.Branch{TaskID: g.ID + "/f", Name: "mill/" + g.ID + "/f", Base: "main", BaseSHA: newBase, StartSHA: start, HeadSHA: head, GateSHA: head, Worktree: fWT}
	ldVerified(t, s, br)
	o.TaskID = br.TaskID
	return &utdFanIn{o: o, br: br, oldBase: oldBase, newBase: newBase}
}

func TestPublishedUpToDateWhenFanInHeadStillCarriesLandedDependencyMerge(t *testing.T) {
	t.Parallel()
	f := newUtdFanIn(t)
	ctx := context.Background()
	if _, err := Publish(ctx, f.o); err != nil {
		t.Fatalf("publish the fan-in task: %v", err)
	}
	br, err := f.o.Store.GetBranch(ctx, f.br.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	root := f.o.Paths.Root
	if git(t, root, "rev-parse", br.PublishedSHA+"^") != f.newBase {
		t.Fatal("fixture: published commit is not on the current base")
	}
	if git(t, root, "rev-parse", br.PublishedSHA+"^{tree}") == git(t, root, "rev-parse", br.HeadSHA+"^{tree}") {
		t.Fatal("fixture: head tree equals the published tree")
	}
	if got := git(t, root, "diff", "--name-only", f.newBase, br.PublishedSHA); got != "f.txt" {
		t.Fatalf("fixture: published commit changes %q, want only f.txt", got)
	}
	ok, err := PublishedUpToDate(ctx, f.o, f.task(t), br)
	if err != nil || !ok {
		t.Fatalf("PublishedUpToDate = %v, %v; want true", ok, err)
	}
}

func TestPublishedUpToDateFalseWhenFanInHeadHasNewOwnChange(t *testing.T) {
	t.Parallel()
	f := newUtdFanIn(t)
	ctx := context.Background()
	if _, err := Publish(ctx, f.o); err != nil {
		t.Fatalf("publish the fan-in task: %v", err)
	}
	br, err := f.o.Store.GetBranch(ctx, f.br.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	head := ldCommit(t, br.Worktree, "more.txt")
	br.HeadSHA, br.GateSHA = head, head
	if err := f.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	ok, err := PublishedUpToDate(ctx, f.o, f.task(t), br)
	if err != nil || ok {
		t.Fatalf("PublishedUpToDate = %v, %v; want false", ok, err)
	}
}

func (f *utdFanIn) task(t *testing.T) store.Task {
	t.Helper()
	tk, err := f.o.Store.GetTask(context.Background(), f.br.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}
