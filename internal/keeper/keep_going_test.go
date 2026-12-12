package keeper

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// keepGoingBadPlan replaces goal's plan with one that cannot be read.
func keepGoingBadPlan(t *testing.T, s *store.Store, goal string) {
	t.Helper()
	ctx := context.Background()
	g, err := s.GetGoal(ctx, goal)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetGoalStatus(ctx, goal, store.GoalDraft, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateGoalPlan(ctx, goal, json.RawMessage("{broken")); err != nil {
		t.Fatal(err)
	}
	if err := s.SetGoalStatus(ctx, goal, g.Status, ""); err != nil {
		t.Fatal(err)
	}
}

func TestCombinedCheckIgnoresACorruptApprovedPlan(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "test -f shared.txt", []string{"a", "b"}, nil)
	ctx := context.Background()
	keepGoingBadPlan(t, e.o.Store, e.goal)

	// The goal's tasks are checked whether it is found by listing, named, or its task named.
	named, task := e.o, e.o
	named.Goal, task.Tasks = e.goal, []string{e.ids[0], e.ids[1]}
	for _, o := range []Options{e.o, named, task} {
		e.out.Reset()
		res, err := Combined(ctx, o)
		if err != nil {
			t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
		}
		if !res.Ran || !res.Passed || strings.Join(res.Branches, " ") != strings.Join(e.ids, " ") {
			t.Errorf("result = %+v, want a green check of %v", res, e.ids)
		}
		if strings.Contains(e.out.String(), "unreadable plan") || strings.Contains(e.out.String(), "left out") {
			t.Errorf("the goal's stored plan was read:\n%s", e.out)
		}
	}
}

func TestKeepRestacksAFanInWhoseGoalHasACorruptPlan(t *testing.T) {
	t.Parallel()
	// b's new commit changes the line c changes, so c's own commit conflicts on replay.
	resolvedFan := "one\ntwo b c\nthree\nfour\nfive a\n"
	f := setupFanIn(t, "test -f c.txt && test -f b.txt && grep -q 'two b c' fan.txt && grep -q 'five a' fan.txt", runner.Script{
		runner.RoleResolver: {resolverStep(map[string]string{"fan.txt": resolvedFan})},
		runner.RoleVerifier: {verdictStep("pass")},
	})
	bNew := f.moveParent(t, "g2/b", f.bWT, "fan.txt", "one\ntwo b\nthree\nfour\nfive\n")
	keepGoingBadPlan(t, f.o.Store, "g2")

	res := f.pass(t)
	if len(res.Rebased) != 1 || res.Rebased[0].TaskID != fanInID || len(res.Blocked) != 0 || len(res.Skipped) != 0 {
		t.Fatalf("result = %+v, want %s restacked\n%s", res, fanInID, f.out)
	}
	if strings.Contains(f.out.String(), "unreadable plan") {
		t.Errorf("the goal's stored plan was read:\n%s", f.out)
	}
	br, _ := f.o.Store.GetBranch(context.Background(), fanInID)
	if br.BaseSHA != bNew || br.Base != f.bBranch || !f.isAncestor(t, bNew, br.HeadSHA) || !f.isAncestor(t, f.aHead, br.HeadSHA) {
		t.Errorf("branch = %+v, want c on b's new head %s with a merged", br, bNew)
	}
}

func TestKeepReportsAFailingCIPollOnceAndGoesOn(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", nil, true)
	ctx := context.Background()
	if _, err := e.o.Store.AppendEvent(ctx, cistatus.Event, "g1", taskID, "corrupt"); err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	e.o.Stderr = &errOut
	if _, err := Pass(ctx, e.o); err != nil {
		t.Fatalf("the pass stopped: %v", err)
	}
	if n := strings.Count(errOut.String(), "corrupt "+cistatus.Event); n != 1 {
		t.Errorf("the failure is reported %d times, want 1:\n%s", n, &errOut)
	}
}
