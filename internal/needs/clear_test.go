package needs

import (
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

func ncTaskItem(t *testing.T, items []Item, id string) Item {
	t.Helper()
	for _, it := range items {
		if it.TaskID == id && it.Kind == KindDecide {
			return it
		}
	}
	t.Fatalf("items = %+v, want a decide item for %s", items, id)
	return Item{}
}

func TestNeedsClearSelfClearingBlockIsInformationWithItsCondition(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"})
	f.stop("g1/b", store.TaskBlocked, "starting point failed: g1/a broke it")
	if err := f.s.SetBlockClear(f.ctx, "g1/b", store.BlockClear{Kind: store.ClearTaskLands, Ref: "g1/a"}); err != nil {
		t.Fatal(err)
	}
	it := ncTaskItem(t, nrcCompute(f, Options{}), "g1/b")
	if !it.Info || it.Command != "" || it.Key != "" {
		t.Errorf("item = %+v, want informational with no command or key", it)
	}
	if it.ClearKind != store.ClearTaskLands || it.Clears != "clears when g1/a lands" || it.What != "blocked; clears when g1/a lands" {
		t.Errorf("item = %+v, want clear kind %s, clears and what naming g1/a landing", it, store.ClearTaskLands)
	}
}

func TestNeedsClearOperatorBlockKeepsRetryAndWaitsForTheOperator(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.stop("g1/a", store.TaskBlocked, "check failed")
	it := ncTaskItem(t, nrcCompute(f, Options{}), "g1/a")
	if it.Info || it.Command != "mill run g1 --retry-blocked" || it.Key != "r" {
		t.Errorf("item = %+v, want the retry command and key", it)
	}
	if it.ClearKind != store.ClearOperator || it.Clears != "waits for the operator" || it.What != "fix the cause and retry, or drop; waits for the operator" {
		t.Errorf("item = %+v, want an operator block that says it waits for the operator", it)
	}
}

func TestHostHoldOfLiveRunIsOneInformationalHostItem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	h := store.RunHold{Kind: store.RunHoldHost, What: "herdr is not running", Since: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), PID: 4242}
	if err := f.s.SetRunHold(f.ctx, nuRoot, h); err != nil {
		t.Fatal(err)
	}
	got := nrcCompute(f, Options{Root: nuRoot, RunPID: 4242})
	its := nuKinds(got, KindHost)
	if len(its) != 1 || len(nuKinds(got, KindUnreachable)) != 0 {
		t.Fatalf("items = %+v, want one host item and no unreachable item", got)
	}
	it := its[0]
	want := "host does not work: herdr is not running; task starts held since 2026-01-02T03:04:05Z"
	if !it.Info || it.Key != "" || it.Command != "" || it.Subject() != "host" || it.What != want {
		t.Errorf("item = %+v (subject %q), want info, no key or command, subject host, what %q", it, it.Subject(), want)
	}
	if got := nuKinds(nrcCompute(f, Options{Root: nuRoot, RunPID: 99}), KindHost); len(got) != 0 {
		t.Errorf("another run lists %+v, want no host item", got)
	}
}
