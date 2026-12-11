package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestFlakyGateHoldKeepsApprovalAndMarksTheHead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "mill.db"))
	if err := s.CreateTask(ctx, spec("t1")); err != nil {
		t.Fatal(err)
	}
	for _, st := range []string{TaskRunning, TaskVerified} {
		if err := s.SetTaskStatus(ctx, "t1", st, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	br := Branch{TaskID: "t1", Name: "mill/t1", Base: "main", HeadSHA: "h1"}
	if err := s.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveTask(ctx, "t1", 1); err != nil {
		t.Fatal(err)
	}
	d := GateFlakyBlockedData{Commands: []string{"c"}, Tests: map[string][]string{}, Goals: []string{"g1"}, Phase: "sync", Head: "h1"}
	if err := s.HoldFlaky(ctx, "t1", TaskPending, "flaky", d); err == nil {
		t.Error("a task that was pending was held")
	}
	if err := s.HoldFlaky(ctx, "t1", TaskVerified, "flaky", d); err != nil {
		t.Fatal(err)
	}
	tk, err := s.GetTask(ctx, "t1")
	if err != nil || tk.Status != TaskBlocked || tk.RestackBlockedFrom != TaskVerified || tk.Reason != "flaky" || !tk.Approved {
		t.Errorf("task = %+v, %v", tk, err)
	}
	flaky := func(what string, want bool) {
		t.Helper()
		b, err := s.GetBranch(ctx, "t1")
		if err != nil || b.FlakyAtHead() != want {
			t.Errorf("%s: flaky at head = %v, %v; want %v", what, b.FlakyAtHead(), err, want)
		}
	}
	flaky("held", true)
	if err := s.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	flaky("row saved again", true)
	br.HeadSHA = "h2"
	if err := s.SetBranchHead(ctx, br); err != nil {
		t.Fatal(err)
	}
	flaky("moved", false)
	br.HeadSHA = "h1"
	if err := s.SetBranchHead(ctx, br); err != nil {
		t.Fatal(err)
	}
	flaky("moved back", true)
	if err := s.SetBranchGate(ctx, "t1", "h1"); err != nil {
		t.Fatal(err)
	}
	flaky("gate passed", false)
}

func TestMigrationAddsTheFlakyGateHeadToExistingBranches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	old, err := openWith(ctx, path, migrations[:33])
	if err != nil {
		t.Fatal(err)
	}
	if err := old.CreateTask(ctx, spec("t1")); err != nil {
		t.Fatal(err)
	}
	if err := old.SaveBranch(ctx, Branch{TaskID: "t1", Name: "mill/t1", Base: "main", HeadSHA: "h1"}); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if !migrations[33].Additive {
		t.Error("migration 34 is not additive")
	}
	s := open(t, path)
	if b, err := s.GetBranch(ctx, "t1"); err != nil || b.HeadSHA != "h1" || b.FlakySHA != "" {
		t.Errorf("branch = %+v, %v", b, err)
	}
}
