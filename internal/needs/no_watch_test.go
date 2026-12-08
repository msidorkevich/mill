package needs

import (
	"reflect"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

var nnwNow = time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)

// nnwFixture has goal g1 with the published task g1/a.
func nnwFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "")
	return f
}

// nnwCompute computes the items with a stale merge check and the watch lookup watch.
func nnwCompute(f *fixture, watch func(string) (store.KeeperWatch, bool)) []Item {
	f.t.Helper()
	got, err := Compute(f.ctx, f.s, Options{Base: "main", Watch: watch,
		Now: func() time.Time { return nnwNow }})
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}

// nnwWatch is a lookup that finds w for every goal.
func nnwWatch(w store.KeeperWatch) func(string) (store.KeeperWatch, bool) {
	return func(string) (store.KeeperWatch, bool) { return w, true }
}

func nnwNone(string) (store.KeeperWatch, bool) { return store.KeeperWatch{}, false }

// nnwKinds counts the items of each kind.
func nnwKinds(items []Item) map[string]int {
	n := map[string]int{}
	for _, it := range items {
		n[it.Kind]++
	}
	return n
}

func TestNoWatchNotCheckedWithoutWatchOption(t *testing.T) {
	t.Parallel()
	f := nnwFixture(t)
	got := nnwKinds(nnwCompute(f, nil))
	want := map[string]int{KindStaleMerges: 1, KindMerge: 1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("kinds = %v, want %v", got, want)
	}
}

func TestNoWatchItemForMissingDeadOrFailedWatch(t *testing.T) {
	t.Parallel()
	f := nnwFixture(t)
	const gone = "no keeper watch: merges and CI are not checked"
	ago := nnwNow.Add(-7 * time.Minute)
	for _, c := range []struct {
		name         string
		watch        func(string) (store.KeeperWatch, bool)
		what, reason string
	}{
		{"missing", nnwNone, gone, ""},
		{"dead", nnwWatch(store.KeeperWatch{}), gone, ""},
		{"dead after a pass", nnwWatch(store.KeeperWatch{PassStartedAt: ago.Add(-time.Minute), PassEndedAt: ago}),
			gone + "; last pass 7 minutes ago", ""},
		{"failed pass", nnwWatch(store.KeeperWatch{Live: true, PassEndedAt: ago, PassError: "gh: boom"}),
			"keeper pass failed; last pass 7 minutes ago", "gh: boom"},
	} {
		got := nnwCompute(f, c.watch)
		want := Item{Kind: KindNoWatch, GoalID: "g1", What: c.what, Reason: c.reason,
			Command: "mill keep g1 --watch", Key: "k"}
		if len(got) != 2 || got[1].Kind != KindMerge {
			t.Fatalf("%s: Compute = %+v, want a no-watch then a merge item", c.name, got)
		}
		want.Title = got[0].Title
		if !reflect.DeepEqual(got[0], want) {
			t.Errorf("%s: item = %+v, want %+v", c.name, got[0], want)
		}
	}
}

func TestNoWatchNoItemForLiveHealthyWatch(t *testing.T) {
	t.Parallel()
	f := nnwFixture(t)
	for name, w := range map[string]store.KeeperWatch{
		"succeeded":                {Live: true, PassEndedAt: nnwNow},
		"no pass yet":              {Live: true},
		"retrying after a failure": {Live: true, PassError: "boom", PassRunning: true},
	} {
		got := nnwKinds(nnwCompute(f, nnwWatch(w)))
		want := map[string]int{KindStaleMerges: 1, KindMerge: 1}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: kinds = %v, want %v", name, got, want)
		}
	}
}

func TestNoWatchNoItemWithoutPublishedTasksOrWhenLanded(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	if n := nnwKinds(nnwCompute(f, nnwNone))[KindNoWatch]; n != 0 {
		t.Fatalf("without published tasks: %d no-watch items, want 0", n)
	}
	f.publish("g1/a", "main", "")
	if err := f.s.SetGoalStatus(f.ctx, "g1", store.GoalLanded, ""); err != nil {
		t.Fatal(err)
	}
	if n := nnwKinds(nnwCompute(f, nnwNone))[KindNoWatch]; n != 0 {
		t.Fatalf("landed goal: %d no-watch items, want 0", n)
	}
}
