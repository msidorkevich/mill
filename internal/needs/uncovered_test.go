package needs

import (
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// uncoveredItems computes the items with opts onto main, for a repository whose run lock was
// probed (Root set), and keeps the uncovered ones.
func uncoveredItems(f *fixture, opts Options) []Item {
	f.t.Helper()
	opts.Base, opts.Root = "main", f.t.TempDir()
	got, err := Compute(f.ctx, f.s, opts)
	if err != nil {
		f.t.Fatal(err)
	}
	var out []Item
	for _, it := range got {
		if it.Kind == KindUncovered {
			out = append(out, it)
		}
	}
	return out
}

func TestUncoveredItemForSelfClearingBlockWithoutLiveRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.goal([]string{"a"})
	f.stop("g1/a", store.TaskBlocked, "the machine slept")
	if err := f.s.SetBlockClear(f.ctx, "g1/a", store.BlockClear{Kind: store.ClearSlept, Free: true}); err != nil {
		t.Fatal(err)
	}
	got := uncoveredItems(f, Options{})
	want := Item{Kind: KindUncovered, GoalID: g, Title: "goal",
		What:    "unfinished work and no live mill run covers this goal",
		Command: "mill run " + g + " --retry-blocked"}
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("uncovered items = %+v, want [%+v]", got, want)
	}
}

func TestUncoveredItemNamesPlainRunWhenBlockWaitsForWorkToLand(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.goal([]string{"a"}, []string{"b"})
	f.status("g1/a", store.TaskRunning)
	f.stop("g1/b", store.TaskBlocked, "check failed")
	if err := f.s.SetBlockClear(f.ctx, "g1/b", store.BlockClear{Kind: store.ClearTaskLands, Ref: "g1/a"}); err != nil {
		t.Fatal(err)
	}
	got := uncoveredItems(f, Options{})
	if len(got) != 1 || got[0].Command != "mill run "+g {
		t.Fatalf("uncovered items = %+v, want one naming mill run %s: retrying g1/b before g1/a lands only blocks it again", got, g)
	}
}

func TestUncoveredItemForEachKindOfUnfinishedWork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		set  func(f *fixture)
	}{
		{"running", func(f *fixture) { f.status("g1/a", store.TaskRunning) }},
		{"published", func(f *fixture) { f.publish("g1/a", "main", "") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.goal([]string{"a"})
			tc.set(f)
			got := uncoveredItems(f, Options{})
			if len(got) != 1 || got[0].Command != "mill run g1 --retry-blocked" {
				t.Fatalf("uncovered items = %+v, want one naming mill run g1 --retry-blocked", got)
			}
		})
	}
}

func TestUncoveredItemAbsentWhenLiveRunCoversGoal(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"})
	f.publish("g1/a", "main", "")
	f.status("g1/b", store.TaskRunning)
	if got := uncoveredItems(f, Options{RunPID: 42, RunGoals: func(string) bool { return true }}); len(got) != 0 {
		t.Fatalf("uncovered items = %+v, want none while a live run covers the goal", got)
	}
	// A run of another goal does not cover this one.
	if got := uncoveredItems(f, Options{RunPID: 42, RunGoals: func(g string) bool { return g == "g2" }}); len(got) != 1 {
		t.Fatalf("uncovered items = %+v, want one when the live run covers another goal", got)
	}
}

func TestUncoveredItemLeftOutWhenGoalAlreadyOffersItsRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	got, err := Compute(f.ctx, f.s, Options{Base: "main", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, it := range got {
		kinds = append(kinds, it.Kind)
	}
	if !reflect.DeepEqual(kinds, []string{KindRunGoal}) {
		t.Fatalf("kinds = %v, want only %s: its mill run already covers the pending task", kinds, KindRunGoal)
	}
}

func TestUncoveredItemAbsentWhenRunLockNotProbed(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.status("g1/a", store.TaskRunning)
	got, err := Compute(f.ctx, f.s, Options{Base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range got {
		if it.Kind == KindUncovered {
			t.Fatalf("item %+v, want no uncovered item when the run lock was not probed", it)
		}
	}
}

func TestUncoveredItemAbsentForOperatorBlockAndLandedWork(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"})
	f.stop("g1/a", store.TaskBlocked, "the gate failed")
	if err := f.s.SetBlockClear(f.ctx, "g1/a", store.BlockClear{Kind: store.ClearOperator}); err != nil {
		t.Fatal(err)
	}
	f.status("g1/b", store.TaskLanded)
	if got := uncoveredItems(f, Options{}); len(got) != 0 {
		t.Fatalf("uncovered items = %+v, want none: only the operator clears the block", got)
	}
}
