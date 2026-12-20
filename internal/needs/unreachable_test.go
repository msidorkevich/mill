package needs

import (
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

const nuRoot = "/repo"

func nuHold(f *fixture, pid int) {
	f.t.Helper()
	h := store.RunHold{Kind: store.RunHoldUnreachable, What: "dial tcp: no route", Since: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), PID: pid}
	if err := f.s.SetRunHold(f.ctx, nuRoot, h); err != nil {
		f.t.Fatal(err)
	}
}

func nuKinds(items []Item, kind string) []Item {
	var out []Item
	for _, it := range items {
		if it.Kind == kind {
			out = append(out, it)
		}
	}
	return out
}

func TestUnreachableHoldOfLiveRunIsOneInformationalItem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	nuHold(f, 4242)
	got := nrcCompute(f, Options{Root: nuRoot, RunPID: 4242})
	its := nuKinds(got, KindUnreachable)
	if len(its) != 1 {
		t.Fatalf("items = %+v, want one unreachable item", got)
	}
	it := its[0]
	want := "the API or origin cannot be reached since 2026-01-02T03:04:05Z: no agent starts or publishes until it can (dial tcp: no route)"
	if !it.Info || it.Key != "" || it.Command != "" || it.Subject() != "network" || it.What != want {
		t.Errorf("item = %+v (subject %q), want info, no key or command, subject network, what %q", it, it.Subject(), want)
	}
}

func TestUnreachableHoldOfOtherProcessListsNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	nuHold(f, 4242)
	for _, pid := range []int{0, 99} {
		if got := nuKinds(nrcCompute(f, Options{Root: nuRoot, RunPID: pid}), KindUnreachable); len(got) != 0 {
			t.Errorf("run pid %d lists %+v, want nothing", pid, got)
		}
	}
}

func TestUnreachableBlockedTaskIsListedAsNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.stop("g1/a", store.TaskBlocked, "unreachable: the API cannot be reached")
	for _, it := range nrcCompute(f, Options{}) {
		if it.TaskID == "g1/a" {
			t.Errorf("item %+v lists the unreachable-blocked task", it)
		}
	}
}
