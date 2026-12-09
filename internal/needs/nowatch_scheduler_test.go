package needs

import (
	"testing"
	"time"
)

// nwsCompute computes the items of nnwFixture with no watch recorded and the given scheduler.
func nwsCompute(f *fixture, scheduler func(string) bool) []Item {
	f.t.Helper()
	got, err := Compute(f.ctx, f.s, Options{Base: "main", Watch: nnwNone, Scheduler: scheduler,
		Now: func() time.Time { return nnwNow }})
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}

func TestNeedsNoWatchItemHiddenWhileSchedulerRuns(t *testing.T) {
	t.Parallel()
	f := nnwFixture(t)
	if n := nnwKinds(nwsCompute(f, nil))[KindNoWatch]; n != 1 {
		t.Fatalf("without a scheduler: %d no-watch items, want 1", n)
	}
	for name, sched := range map[string]func(string) bool{
		"whole repository": func(string) bool { return true },
		"the goal":         func(g string) bool { return g == "g1" },
	} {
		got := nnwKinds(nwsCompute(f, sched))
		if got[KindNoWatch] != 0 || got[KindStaleMerges] != 1 {
			t.Errorf("%s: kinds = %v, want no no-watch item (the stale merge check is still listed)", name, got)
		}
	}
}

func TestNeedsNoWatchItemShownForGoalOutsideSchedulerScope(t *testing.T) {
	t.Parallel()
	f := nnwFixture(t)
	got := nwsCompute(f, func(g string) bool { return g == "g9" })
	var item *Item
	for i := range got {
		if got[i].Kind == KindNoWatch {
			item = &got[i]
		}
	}
	if item == nil {
		t.Fatalf("items = %+v, want a no-watch item for g1", got)
	}
	if item.Command != "mill keep g1 --watch" || item.Key != "k" {
		t.Errorf("item = %+v, want command `mill keep g1 --watch` and key k", *item)
	}
}
