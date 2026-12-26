package fanin

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

type unmovedFixture struct {
	s       *store.Store
	cfg     config.Config
	root    string
	task    store.Task
	baseTip string
	aHead   string
	bHead   string
}

// unmovedSetup builds goal g1: a (on main), b (depends on a), c (depends on a and b). Both
// branches are recorded on their target; tests then move things.
func unmovedSetup(t *testing.T) unmovedFixture {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	fldGit(t, root, "init", "-q", "-b", "main")
	base := fldCommit(t, root, "base")
	fldGit(t, root, "checkout", "-q", "-b", "mill/g1/a", "main")
	aHead := fldCommit(t, root, "a")
	fldGit(t, root, "checkout", "-q", "-b", "mill/g1/b", "mill/g1/a")
	bHead := fldCommit(t, root, "b")
	fldGit(t, root, "checkout", "-q", "main")

	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	var pl plan.Plan
	for _, id := range []string{"a", "b", "c"} {
		spec := taskspec.Spec{ID: id, Title: id, Kind: "implement", Size: "S"}
		switch id {
		case "b":
			spec.DependsOn = []string{"a"}
		case "c":
			spec.DependsOn = []string{"a", "b"}
		}
		pl.Tasks = append(pl.Tasks, spec)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		storetest.SetStatus(t, s, "g1/"+id, store.TaskVerified)
	}
	cfg := config.Default()
	cfg.Remote, cfg.BaseBranch = "", "main"
	f := unmovedFixture{s: s, cfg: cfg, root: root, baseTip: base, aHead: aHead, bHead: bHead}
	f.saveBranch(t, "a", "main", base, aHead)
	f.saveBranch(t, "b", "mill/g1/a", aHead, bHead)
	if f.task, err = s.GetTask(ctx, "g1/c"); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f unmovedFixture) saveBranch(t *testing.T, id, base, baseSHA, head string) {
	t.Helper()
	if err := f.s.SaveBranch(context.Background(), store.Branch{TaskID: "g1/" + id, Name: "mill/g1/" + id, Base: base, BaseSHA: baseSHA, HeadSHA: head}); err != nil {
		t.Fatal(err)
	}
}

func TestUnmovedParentReturnsParentBehindItsDependencyHead(t *testing.T) {
	f := unmovedSetup(t)
	// a was restacked: its head moved, b still records the old one as its base.
	fldGit(t, f.root, "checkout", "-q", "mill/g1/a")
	newA := fldCommit(t, f.root, "a2")
	f.saveBranch(t, "a", "main", f.baseTip, newA)
	got, err := UnmovedParent(context.Background(), f.s, f.cfg, f.root, f.task)
	if err != nil || got != "g1/b" {
		t.Fatalf("got %q, %v; want g1/b", got, err)
	}
}

func TestUnmovedParentReturnsParentBehindBaseTip(t *testing.T) {
	f := unmovedSetup(t)
	fldGit(t, f.root, "checkout", "-q", "main")
	fldCommit(t, f.root, "main2")
	got, err := UnmovedParent(context.Background(), f.s, f.cfg, f.root, f.task)
	if err != nil || got != "g1/a" {
		t.Fatalf("got %q, %v; want g1/a", got, err)
	}
}

func TestUnmovedParentReturnsEmptyWhenAllOnTargetOrLanded(t *testing.T) {
	f := unmovedSetup(t)
	got, err := UnmovedParent(context.Background(), f.s, f.cfg, f.root, f.task)
	if err != nil || got != "" {
		t.Fatalf("on target: got %q, %v", got, err)
	}
	// a lands and main moves: b's target is now the base tip; a counts as moved.
	storetest.SetStatus(t, f.s, "g1/a", store.TaskLanded)
	fldGit(t, f.root, "checkout", "-q", "main")
	tip := fldCommit(t, f.root, "main2")
	fldGit(t, f.root, "checkout", "-q", "mill/g1/b")
	fldGit(t, f.root, "merge", "-q", "--no-edit", "main")
	f.saveBranch(t, "b", "main", tip, fldGit(t, f.root, "rev-parse", "HEAD"))
	got, err = UnmovedParent(context.Background(), f.s, f.cfg, f.root, f.task)
	if err != nil || got != "" {
		t.Fatalf("landed: got %q, %v", got, err)
	}
}

func TestUnmovedParentReturnsParentWhoseTargetIsNotInItsHead(t *testing.T) {
	f := unmovedSetup(t)
	fldGit(t, f.root, "checkout", "-q", "main")
	other := fldCommit(t, f.root, "main2")
	// base sha matches the tip but the head does not contain it.
	f.saveBranch(t, "a", "main", other, f.aHead)
	got, err := UnmovedParent(context.Background(), f.s, f.cfg, f.root, f.task)
	if err != nil || got != "g1/a" {
		t.Fatalf("got %q, %v; want g1/a", got, err)
	}
}

func TestUnmovedParentFailsOnGitError(t *testing.T) {
	f := unmovedSetup(t)
	f.cfg.BaseBranch = "missing"
	got, err := UnmovedParent(context.Background(), f.s, f.cfg, f.root, f.task)
	if err == nil || got != "" || !strings.Contains(err.Error(), "g1/a") {
		t.Fatalf("got %q, %v; want an error naming g1/a", got, err)
	}
}

func TestUnmovedParentFailsOnStoreError(t *testing.T) {
	f := unmovedSetup(t)
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := UnmovedParent(context.Background(), f.s, f.cfg, f.root, f.task)
	if err == nil || got != "" {
		t.Fatalf("got %q, %v; want an error", got, err)
	}
}

func TestUnmovedParentUsesLocalBaseWhenConfiguredRemoteIsMissing(t *testing.T) {
	f := unmovedSetup(t)
	f.cfg.Remote = "origin"
	got, err := UnmovedParent(context.Background(), f.s, f.cfg, f.root, f.task)
	if err != nil || got != "" {
		t.Fatalf("on target: got %q, %v", got, err)
	}
	fldGit(t, f.root, "checkout", "-q", "main")
	fldCommit(t, f.root, "main2")
	got, err = UnmovedParent(context.Background(), f.s, f.cfg, f.root, f.task)
	if err != nil || got != "g1/a" {
		t.Fatalf("got %q, %v; want g1/a", got, err)
	}
}

func TestUnmovedParentUsesRemoteTrackingBaseWhenRemoteExists(t *testing.T) {
	f := unmovedSetup(t)
	f.cfg.Remote = "origin"
	fldGit(t, f.root, "remote", "add", "origin", t.TempDir())
	fldGit(t, f.root, "checkout", "-q", "main")
	tip := fldCommit(t, f.root, "main2")
	// The local main moved, but origin/main is still on the base a was built on.
	fldGit(t, f.root, "update-ref", "refs/remotes/origin/main", f.baseTip)
	got, err := UnmovedParent(context.Background(), f.s, f.cfg, f.root, f.task)
	if err != nil || got != "" {
		t.Fatalf("origin/main unmoved: got %q, %v", got, err)
	}
	fldGit(t, f.root, "update-ref", "refs/remotes/origin/main", tip)
	got, err = UnmovedParent(context.Background(), f.s, f.cfg, f.root, f.task)
	if err != nil || got != "g1/a" {
		t.Fatalf("got %q, %v; want g1/a", got, err)
	}
}
