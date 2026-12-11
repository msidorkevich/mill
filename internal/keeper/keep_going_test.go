package keeper

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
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

func TestCombinedCheckSkipsAGoalWithAnUnreadablePlan(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "test -f shared.txt", []string{"a", "b"}, nil)
	ctx := context.Background()
	s := e.o.Store
	// Each more goal has one task x with the given status and an unreadable plan.
	badGoal := func(status string) string {
		pl := plan.Plan{Goal: "bad", Tasks: []taskspec.Spec{{ID: "x", Title: "x", Kind: "implement", Spec: "x", Acceptance: []string{"x"}, Owns: []string{}, Size: "S"}}}
		raw, _ := json.Marshal(pl)
		g, err := s.CreateGoal(ctx, "bad", raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, s, g.ID+"/x", status)
		keepGoingBadPlan(t, s, g.ID)
		return g.ID
	}
	bad, ended, landed := badGoal(store.TaskVerified), badGoal(store.TaskDropped), badGoal(store.TaskVerified)
	if err := s.SetGoalStatus(ctx, landed, store.GoalLanded, ""); err != nil {
		t.Fatal(err)
	}

	res, err := Combined(ctx, e.o)
	if err != nil {
		t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
	}
	if !res.Ran || !res.Passed || strings.Join(res.Branches, " ") != strings.Join(e.ids, " ") {
		t.Errorf("result = %+v, want a green check of %v", res, e.ids)
	}
	if n := strings.Count(e.out.String(), "goal "+bad+" has an unreadable plan"); n != 1 {
		t.Errorf("goal %s is named %d times, want 1:\n%s", bad, n, e.out)
	}
	for _, g := range []string{ended, landed} {
		if strings.Contains(e.out.String(), "goal "+g) {
			t.Errorf("finished goal %s is reported:\n%s", g, e.out)
		}
	}

	// Asked for by name, the goal or its task is an error.
	named, task := e.o, e.o
	named.Goal, task.Tasks = bad, []string{e.ids[0], bad + "/x"}
	for _, o := range []Options{named, task} {
		if _, err := Combined(ctx, o); err == nil || !strings.Contains(err.Error(), "goal "+bad+" has an unreadable plan") {
			t.Errorf("err = %v, want the unreadable plan", err)
		}
	}
}

func TestKeepGoesOnAfterAFanInWithAnUnreadablePlan(t *testing.T) {
	t.Parallel()
	f := setupFanIn(t, "true", nil)
	f.moveParent(t, "g2/b", f.bWT, "b2.txt", "more b\n")
	keepGoingBadPlan(t, f.o.Store, "g2")
	var out bytes.Buffer
	f.o.Out = &out
	res, err := Pass(context.Background(), f.o)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, sk := range res.Skipped {
		if sk.TaskID == fanInID {
			n++
		}
	}
	if n != 1 || strings.Count(out.String(), "unreadable plan") != 1 || len(res.Rebased) != 0 {
		t.Errorf("result = %+v, want %s skipped once; log:\n%s", res, fanInID, &out)
	}
	f.assertFanInUnchanged(t)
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
