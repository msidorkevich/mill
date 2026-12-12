package publish

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// rrCorruptPlan replaces the stored plan of approved goal goal with JSON that cannot be read.
func rrCorruptPlan(t *testing.T, s *store.Store, goal string) {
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

func TestPublishStacksOnTheDeepestParentDespiteACorruptPlan(t *testing.T) {
	t.Parallel()
	f := newLandedDepStack(t, true)
	ctx := context.Background()
	f.restackParent(t)
	goal, _ := store.SplitTaskID(f.c.TaskID)
	rrCorruptPlan(t, f.o.Store, goal)

	res, err := Publish(ctx, f.o)
	if err != nil {
		t.Fatalf("publish of c with a corrupt goals.plan = %v", err)
	}
	pub := git(t, f.o.Paths.Root, "rev-parse", "refs/remotes/origin/review/"+f.p.TaskID)
	if res.Onto != "review/"+f.p.TaskID || res.Parent != pub {
		t.Errorf("result = %+v, want c on review/%s at %s", res, f.p.TaskID, pub)
	}
	if git(t, f.bare, "rev-parse", "refs/heads/review/"+f.c.TaskID) != res.SHA {
		t.Errorf("review/%s is not at the published commit %s", f.c.TaskID, res.SHA)
	}
}
