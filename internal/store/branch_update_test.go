package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestBranchSaveKeepsConcurrentPublishedSHA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "mill.db"))
	if err := s.CreateTask(ctx, spec("g1/a")); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveBranch(ctx, Branch{TaskID: "g1/a", Name: "mill/g1/a", Base: "main", BaseSHA: "b0", StartSHA: "b0", HeadSHA: "h1", Worktree: "/wt"}); err != nil {
		t.Fatal(err)
	}
	// Two processes read the row; one publishes it, the other then writes its stale copy.
	stale, err := s.GetBranch(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetBranchPublished(ctx, "g1/a", "review/g1/a", "p1"); err != nil {
		t.Fatal(err)
	}
	check := func(step string) {
		t.Helper()
		b, err := s.GetBranch(ctx, "g1/a")
		if err != nil || b.PublishedRef != "review/g1/a" || b.PublishedSHA != "p1" {
			t.Fatalf("after %s: branch = %+v, %v; want published as review/g1/a at p1", step, b, err)
		}
	}
	if err := s.SetBranchGate(ctx, "g1/a", stale.HeadSHA); err != nil {
		t.Fatal(err)
	}
	check("the gate result")
	stale.Base, stale.BaseSHA, stale.StartSHA, stale.HeadSHA = "main", "b1", "b1", "h2"
	if err := s.SetBranchHead(ctx, stale); err != nil {
		t.Fatal(err)
	}
	check("a restack")
	if err := s.SetBranchBase(ctx, "g1/a", "main", "b2"); err != nil {
		t.Fatal(err)
	}
	check("a base update")
	if err := s.SaveBranch(ctx, stale); err != nil {
		t.Fatal(err)
	}
	check("a whole-row save of the stale copy")
	b, err := s.GetBranch(ctx, "g1/a")
	if err != nil || b.HeadSHA != "h2" || b.BaseSHA != "b1" || b.GateSHA != "" {
		t.Errorf("branch = %+v, %v; want the stale copy's head fields written", b, err)
	}
	if err := s.SetBranchPublished(ctx, "g1/a", "", ""); err == nil {
		t.Error("an empty publish was recorded, want it refused")
	}
	check("a refused empty publish")
	if err := s.UnpublishBranch(ctx, "g1/a"); err != nil {
		t.Fatal(err)
	}
	if b, err := s.GetBranch(ctx, "g1/a"); err != nil || b.PublishedRef != "" || b.PublishedSHA != "" {
		t.Errorf("after unpublish: branch = %+v, %v; want no published commit", b, err)
	}
	if err := s.SetBranchGate(ctx, "g1/none", "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("gate of a task without a branch = %v, want ErrNotFound", err)
	}
}
