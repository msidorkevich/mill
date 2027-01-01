package flakyfix

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/store"
)

const bflWhere = "at commit abc123 of main"

// bflPropose proposes the fix of tests, which failed on the base branch.
func bflPropose(t *testing.T, s *store.Store, cfg config.Config, head string, tests ...string) Proposal {
	t.Helper()
	p, err := Propose(context.Background(), s, cfg, Seen{
		Where: bflWhere, Runs: []gate.FlakyRun{flakyGoalRun(tests...)}, Dir: t.TempDir(), Head: head,
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// bflForTask returns the for_task of the one event of kind that goal id has.
func bflForTask(t *testing.T, s *store.Store, id, kind string) string {
	t.Helper()
	evs := goalEvents(t, s, id, kind)
	if len(evs) != 1 {
		t.Fatalf("got %d %s events, want 1", len(evs), kind)
	}
	var d map[string]any
	if err := json.Unmarshal(evs[0].Data, &d); err != nil {
		t.Fatal(err)
	}
	v, ok := d["for_task"].(string)
	if !ok {
		t.Fatalf("%s has no for_task: %s", kind, evs[0].Data)
	}
	return v
}

func bflGoalCount(t *testing.T, s *store.Store) int {
	t.Helper()
	goals, err := s.OpenFlakyFixGoals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(goals)
}

func TestBaseFailureDraftsAGoalThatSaysTheBaseCIFailedTwice(t *testing.T) {
	s := flakyGoalNewStore(t)
	p := bflPropose(t, s, flakyGoalConfig(flakyGoalRule), "", "TestA")
	if p.New == "" || len(p.Goals) != 1 || p.Goals[0] != p.New || p.Approved {
		t.Fatalf("Proposal = %+v, want one new draft goal", p)
	}
	if got := bflForTask(t, s, p.New, "flaky-fix-drafted"); got != "" {
		t.Errorf("flaky-fix-drafted for_task = %q, want empty", got)
	}
	spec := flakyGoalTask(t, s, p.New).Spec
	for _, want := range []string{"The CI of the base branch failed twice on the same tests, " + bflWhere + ".", "the test TestA"} {
		if !strings.Contains(spec, want) {
			t.Errorf("spec lacks %q:\n%s", want, spec)
		}
	}
	for _, not := range []string{"Seen in task", "passed when it was run again"} {
		if strings.Contains(spec, not) {
			t.Errorf("spec says %q:\n%s", not, spec)
		}
	}
}

func TestBaseFailureReusesTheOpenGoalOfTheTest(t *testing.T) {
	s := flakyGoalNewStore(t)
	cfg := flakyGoalConfig(flakyGoalRule)
	first := bflPropose(t, s, cfg, "", "TestA")
	// A Head makes Propose look for landed fixes too.
	second := bflPropose(t, s, cfg, "HEAD", "TestA")
	if second.New != "" || len(second.Goals) != 1 || second.Goals[0] != first.New {
		t.Errorf("second Proposal = %+v, want goal %s and no new one", second, first.New)
	}
	if n := bflGoalCount(t, s); n != 1 {
		t.Errorf("got %d open fix goals, want 1", n)
	}
}

func TestBaseFailureWithTheSameCauseIsFoldedIntoTheOpenGoal(t *testing.T) {
	s := flakyGoalNewStore(t)
	cfg := flakyGoalConfig(flakyGoalRule)
	propose := func(test string) Proposal {
		p, err := Propose(context.Background(), s, cfg, Seen{Where: bflWhere,
			Runs: []gate.FlakyRun{ffRun("example.com/a", test, "    a_test.go:7: boom")}})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	first := propose("TestA")
	second := propose("TestB")
	if second.New != "" || len(second.Folded) != 1 || second.Folded[0].Goal != first.New {
		t.Errorf("second Proposal = %+v, want TestB folded into %s", second, first.New)
	}
}

func TestBaseFailureGoalIsAutoApproved(t *testing.T) {
	s := flakyGoalNewStore(t)
	p := bflPropose(t, s, autoApproveConfig(true), "", "TestA")
	if !p.Approved {
		t.Fatalf("Proposal = %+v, want it approved", p)
	}
	if st := goalStatus(t, s, p.New); st == store.GoalDraft {
		t.Errorf("goal %s is still a draft", p.New)
	}
	for _, kind := range []string{"flaky-fix-drafted", "flaky-fix-auto-approved"} {
		if got := bflForTask(t, s, p.New, kind); got != "" {
			t.Errorf("%s for_task = %q, want empty", kind, got)
		}
	}
}
