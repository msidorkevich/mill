package needs

import (
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// nrcCompute computes the items with opts onto main.
func nrcCompute(f *fixture, opts Options) []Item {
	f.t.Helper()
	opts.Base = "main"
	got, err := Compute(f.ctx, f.s, opts)
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}

func TestMovingTaskHasOneInformationalItemAfterTheOthers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"blocked"}, []string{"running"}, []string{"verified"}, []string{"published"})
	f.status("g1/blocked", store.TaskBlocked)
	f.status("g1/running", store.TaskRunning)
	f.status("g1/verified", store.TaskVerified)
	f.publish("g1/published", "main", "")
	phases := map[string]string{"g1/blocked": "rebasing onto main", "g1/running": "gate", "g1/verified": "publishing"}
	opts := Options{
		LiveClaim: func(string) bool { return false },
		Moving:    func(id string) string { return phases[id] },
	}
	got := nrcCompute(f, opts)
	if len(got) != 4 || got[0].Kind != KindMerge {
		t.Fatalf("Compute = %+v, want the merge item then three moving items", got)
	}
	for i, id := range []string{"g1/blocked", "g1/running", "g1/verified"} {
		it := got[i+1]
		want := Item{Kind: KindMoving, GoalID: "g1", TaskID: id, Title: it.Title, What: phases[id], Info: true, NoPR: true}
		if !reflect.DeepEqual(it, want) {
			t.Errorf("item = %+v, want %+v", it, want)
		}
	}

	phases["g1/published"] = "rebasing onto main"
	for _, it := range nrcCompute(f, opts) {
		if it.Kind != KindMoving {
			t.Errorf("item %+v, want only moving items (no merge item for a moved task)", it)
		}
	}
}

func TestRunCoversReplacesTheRunGoalItem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"})
	got := nrcCompute(f, Options{RunPID: 42, RunGoals: func(string) bool { return true }})
	want := []Item{{Kind: KindRunCovers, GoalID: "g1", Title: "goal", Info: true,
		What: "2 tasks wait; the running mill run (pid 42) covers this goal"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Compute = %+v, want %+v", got, want)
	}
}
