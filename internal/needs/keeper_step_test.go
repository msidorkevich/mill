package needs

import (
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

func keeperItems(items []Item) []Item {
	var out []Item
	for _, it := range items {
		if it.Kind == KindKeeper {
			out = append(out, it)
		}
	}
	return out
}

func TestNeedsKeeperStepItemNamesStepWaitsOnAndSince(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "")
	since := time.Date(2026, 1, 2, 9, 30, 0, 0, time.UTC)
	w := store.KeeperWatch{Step: "waiting for CI", WaitsOn: "g1/a", StepSince: since, Live: true}
	got, err := Compute(f.ctx, f.s, Options{Base: "main", AutoPublish: true,
		Watch: func(string) (store.KeeperWatch, bool) { return w, true }})
	if err != nil {
		t.Fatal(err)
	}
	ks := keeperItems(got)
	if len(ks) != 1 {
		t.Fatalf("items = %+v, want one keeper item", got)
	}
	k := ks[0]
	if k.GoalID != "g1" || !k.Info || k.KeeperStep != "waiting for CI" || k.KeeperWaitsOn != "g1/a" ||
		k.KeeperStepSince != "2026-01-02T09:30:00Z" || !k.KeeperSince.Equal(since) {
		t.Errorf("keeper item = %+v", k)
	}
}

func TestNeedsKeeperStepItemAbsentWithoutStepOrWork(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "")
	got, err := Compute(f.ctx, f.s, Options{Base: "main", AutoPublish: true,
		Watch: func(string) (store.KeeperWatch, bool) { return store.KeeperWatch{Live: true}, true }})
	if err != nil {
		t.Fatal(err)
	}
	if ks := keeperItems(got); len(ks) != 0 {
		t.Fatalf("keeper items = %+v, want none", ks)
	}
}

func TestNeedsKeeperStepItemListsQueuedAndRunningWork(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"})
	work := []store.KeeperWork{
		{Kind: store.KeeperWorkCIFix, TaskID: "g1/a", State: store.KeeperWorkQueued},
		{Kind: store.KeeperWorkGate, TaskID: "g1/b", State: store.KeeperWorkRunning},
		{Kind: store.KeeperWorkGate, TaskID: "g9/z", State: store.KeeperWorkQueued},
		{Kind: store.KeeperWorkGate, TaskID: "g1/a", State: store.KeeperWorkDone},
	}
	got, err := Compute(f.ctx, f.s, Options{Base: "main", KeeperWork: work})
	if err != nil {
		t.Fatal(err)
	}
	ks := keeperItems(got)
	if len(ks) != 1 {
		t.Fatalf("items = %+v, want one keeper item", got)
	}
	want := []string{"queued: CI fixer for g1/a", "running: gate g1/b"}
	if len(ks[0].KeeperWork) != 2 || ks[0].KeeperWork[0] != want[0] || ks[0].KeeperWork[1] != want[1] {
		t.Errorf("KeeperWork = %q, want %q", ks[0].KeeperWork, want)
	}
	if ks[0].KeeperStep != "" {
		t.Errorf("KeeperStep = %q, want empty", ks[0].KeeperStep)
	}
}
