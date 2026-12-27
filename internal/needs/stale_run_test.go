package needs

import (
	"reflect"
	"testing"
	"time"
)

// staleStart is 2026-03-04 05:06 UTC in a zone east of UTC, so the item must convert it.
var staleStart = time.Date(2026, 3, 4, 7, 6, 7, 0, time.FixedZone("EET", 2*3600))

func staleItems(items []Item) []Item {
	var out []Item
	for _, it := range items {
		if it.Kind == KindRunStale {
			out = append(out, it)
		}
	}
	return out
}

func TestStaleRunListsOneItemForItsGoals(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"})
	got := deadItems(f, Options{StaleRun: &StaleRun{PID: 42, Goals: []string{"g1", "g2"},
		Started: staleStart, Reason: "the mill binary changed since the run started"}})
	want := []Item{{Kind: KindRunStale,
		What:    "the run of g1, g2 uses an older mill binary (started 2026-03-04 05:06 UTC): restart it",
		Reason:  "the mill binary changed since the run started",
		Command: "kill 42, then mill run g1 g2"}}
	if s := staleItems(got); !reflect.DeepEqual(s, want) {
		t.Fatalf("run-stale items = %+v, want %+v", s, want)
	}
	if got[0].Kind != KindRunStale {
		t.Fatalf("first item = %+v, want the run-stale item at the top", got[0])
	}
}

func TestStaleRunOfEveryGoal(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"})
	got := deadItems(f, Options{StaleRun: &StaleRun{PID: 7, Started: staleStart, Reason: "config changed"}})
	want := []Item{{Kind: KindRunStale,
		What:    "the run of every goal uses an older mill binary (started 2026-03-04 05:06 UTC): restart it",
		Reason:  "config changed",
		Command: "kill 7, then mill run"}}
	if s := staleItems(got); !reflect.DeepEqual(s, want) {
		t.Fatalf("run-stale items = %+v, want %+v", s, want)
	}
	it := got[0]
	if it.Info || it.Key != "" || it.GoalID != "" {
		t.Fatalf("item = %+v, want not Info, empty Key and GoalID", it)
	}
	if s := it.Subject(); s != "run" {
		t.Fatalf("Subject() = %q, want %q", s, "run")
	}
}

func TestStaleRunSitsAboveBatteryItem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	got := deadItems(f, Options{StaleRun: &StaleRun{PID: 7, Started: staleStart},
		Battery: &Battery{What: "on battery"}})
	if len(got) != 2 || got[0].Kind != KindRunStale || got[1].Kind != KindBattery {
		t.Fatalf("items = %+v, want the run-stale item then the battery item", got)
	}
}

func TestNoStaleRunListsNoRunStaleItem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"})
	got := deadItems(f, Options{})
	if s := staleItems(got); len(s) != 0 {
		t.Fatalf("run-stale items = %+v, want none", s)
	}
}
