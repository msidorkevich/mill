package flakyfix

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// unnamedFlakyWhy is the why AutoApprove gives for a draft that fixes no failing test.
const unnamedFlakyWhy = "no failing test named: a flaky-fix goal needs a test to fix"

func TestUnnamedFlakyCommandDraftStaysDraft(t *testing.T) {
	ctx := context.Background()
	s := flakyGoalNewStore(t)
	cfg := autoApproveConfig(true)
	p := flakyGoalPropose(t, s, cfg, flakyGoalRun())
	if p.New == "" {
		t.Fatal("Propose created no goal")
	}
	if p.Approved {
		t.Error("Proposal.Approved = true, want false for a command with no named test")
	}
	if st := goalStatus(t, s, p.New); st != store.GoalDraft {
		t.Errorf("goal %s is %s, want draft", p.New, st)
	}
	if n := len(goalEvents(t, s, p.New, "flaky-fix-auto-approved")); n != 0 {
		t.Errorf("got %d flaky-fix-auto-approved events, want none", n)
	}
	ok, why, err := AutoApprove(ctx, s, cfg, p.New, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Error("AutoApprove approved a draft with no named failing test")
	}
	if why != unnamedFlakyWhy {
		t.Errorf("why = %q, want %q", why, unnamedFlakyWhy)
	}
}

func TestUnnamedFlakyDraftIsStillDraftedWithAutoApproveOn(t *testing.T) {
	s := flakyGoalNewStore(t)
	p := flakyGoalPropose(t, s, autoApproveConfig(true), flakyGoalRun())
	if p.New == "" {
		t.Fatal("Propose created no goal")
	}
	if n := len(goalEvents(t, s, p.New, "flaky-fix-drafted")); n != 1 {
		t.Errorf("got %d flaky-fix-drafted events, want 1", n)
	}
}

func TestNamedFlakyTestDraftIsAutoApprovedWithAutoApproveOn(t *testing.T) {
	s := flakyGoalNewStore(t)
	p := flakyGoalPropose(t, s, autoApproveConfig(true), flakyGoalRun("TestA"))
	if p.New == "" {
		t.Fatal("Propose created no goal")
	}
	if !p.Approved {
		t.Error("Proposal.Approved = false, want true for a named flaky test")
	}
	if st := goalStatus(t, s, p.New); st == store.GoalDraft {
		t.Errorf("goal %s is still a draft, want approved", p.New)
	}
}
