package flakyfix

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// autoApproveConfig is the flaky-fix config with auto_approve_flaky_fix as on.
func autoApproveConfig(on bool) config.Config {
	cfg := flakyGoalConfig(flakyGoalRule)
	cfg.AutoApproveFlakyFix = on
	return cfg
}

// goalEvents returns the events of kind recorded for goal id.
func goalEvents(t *testing.T, s *store.Store, id, kind string) []store.Event {
	t.Helper()
	evs, err := s.QueryEvents(context.Background(), store.EventQuery{GoalID: id})
	if err != nil {
		t.Fatal(err)
	}
	var out []store.Event
	for _, e := range evs {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func goalStatus(t *testing.T, s *store.Store, id string) string {
	t.Helper()
	g, err := s.GetGoal(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return g.Status
}

func TestAutoApproveApprovesTheNewDraftByDefault(t *testing.T) {
	s := flakyGoalNewStore(t)
	cfg := flakyGoalConfig(flakyGoalRule)
	cfg.AutoApproveFlakyFix = config.Default().AutoApproveFlakyFix
	p := flakyGoalPropose(t, s, cfg, flakyGoalRun("TestA"))
	if p.New == "" {
		t.Fatal("Propose created no goal")
	}
	if !p.Approved {
		t.Error("Proposal.Approved = false, want true")
	}
	if st := goalStatus(t, s, p.New); st == store.GoalDraft {
		t.Errorf("goal %s is still a draft, want approved", p.New)
	}
	drafted := goalEvents(t, s, p.New, "flaky-fix-drafted")
	if len(drafted) != 1 {
		t.Fatalf("got %d flaky-fix-drafted events, want 1", len(drafted))
	}
	var dd store.FlakyFixDraftedData
	if err := json.Unmarshal(drafted[0].Data, &dd); err != nil {
		t.Fatal(err)
	}
	if dd.ForTask != "t1" || len(dd.PlanSHA256) != 64 {
		t.Errorf("flaky-fix-drafted = %+v, want for_task t1 and a sha256", dd)
	}
	approved := goalEvents(t, s, p.New, "flaky-fix-auto-approved")
	if len(approved) != 1 {
		t.Fatalf("got %d flaky-fix-auto-approved events, want 1", len(approved))
	}
	var ad store.FlakyFixAutoApprovedData
	if err := json.Unmarshal(approved[0].Data, &ad); err != nil {
		t.Fatal(err)
	}
	if ad.ForTask != "t1" {
		t.Errorf("flaky-fix-auto-approved for_task = %q, want t1", ad.ForTask)
	}
	tasks, err := s.GoalTasks(context.Background(), p.New)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 {
		t.Errorf("approved goal has %d tasks, want 1", len(tasks))
	}
}

func TestAutoApproveOffLeavesTheDraft(t *testing.T) {
	s := flakyGoalNewStore(t)
	p := flakyGoalPropose(t, s, autoApproveConfig(false), flakyGoalRun("TestA"))
	if p.New == "" {
		t.Fatal("Propose created no goal")
	}
	if p.Approved {
		t.Error("Proposal.Approved = true, want false")
	}
	if st := goalStatus(t, s, p.New); st != store.GoalDraft {
		t.Errorf("goal %s is %s, want draft", p.New, st)
	}
	if n := len(goalEvents(t, s, p.New, "flaky-fix-auto-approved")); n != 0 {
		t.Errorf("got %d flaky-fix-auto-approved events, want none", n)
	}
	if n := len(goalEvents(t, s, p.New, "flaky-fix-drafted")); n != 1 {
		t.Errorf("got %d flaky-fix-drafted events, want 1", n)
	}
}

func TestAutoApproveRefusesAnEditedPlan(t *testing.T) {
	ctx := context.Background()
	s := flakyGoalNewStore(t)
	p := flakyGoalPropose(t, s, autoApproveConfig(false), flakyGoalRun("TestA"))
	g, err := s.GetGoal(ctx, p.New)
	if err != nil {
		t.Fatal(err)
	}
	pl, err := plan.Parse(g.Plan)
	if err != nil {
		t.Fatal(err)
	}
	pl.Tasks[0].Spec += "\nAlso rewrite the scheduler."
	raw, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateGoalPlan(ctx, p.New, raw); err != nil {
		t.Fatal(err)
	}
	ok, why, err := AutoApprove(ctx, s, autoApproveConfig(true), p.New, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Error("AutoApprove approved an edited plan")
	}
	if !strings.Contains(why, "edited") {
		t.Errorf("why = %q, want it to say the plan was edited", why)
	}
	if st := goalStatus(t, s, p.New); st != store.GoalDraft {
		t.Errorf("goal %s is %s, want draft", p.New, st)
	}
	if n := len(goalEvents(t, s, p.New, "flaky-fix-auto-approved")); n != 0 {
		t.Errorf("got %d flaky-fix-auto-approved events, want none", n)
	}
}

func TestAutoApproveRefusesAPlanOverTheSBudget(t *testing.T) {
	ctx := context.Background()
	s := flakyGoalNewStore(t)
	cfg := autoApproveConfig(true)
	// Two S tasks: their estimated maximum cost is twice what one S task may cost.
	names := []store.FlakyName{{Kind: store.FlakyTest, Name: "TestA"}}
	_, created, err := s.ProposeFlakyFix(ctx, "t1", names, func([]store.FlakyName) (string, json.RawMessage, error) {
		pl := plan.Plan{Goal: "Fix TestA", Assumptions: []string{}}
		for _, id := range []string{"a", "b"} {
			ts := taskspec.Spec{ID: id, Title: id, Kind: "test", Spec: "fix it", Acceptance: []string{"fixed"}}
			ts.ApplyDefaults()
			pl.Tasks = append(pl.Tasks, ts)
		}
		raw, err := json.Marshal(pl)
		return pl.Goal, raw, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := drafted(ctx, s, created, "t1"); err != nil {
		t.Fatal(err)
	}
	ok, why, err := AutoApprove(ctx, s, cfg, created, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Error("AutoApprove approved a plan over the S budget")
	}
	if !strings.Contains(why, "exceeds the S budget") {
		t.Errorf("why = %q, want it to say the estimate exceeds the S budget", why)
	}
	if st := goalStatus(t, s, created); st != store.GoalDraft {
		t.Errorf("goal %s is %s, want draft", created, st)
	}
}
