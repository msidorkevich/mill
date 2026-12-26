package needs

import (
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

func TestKeeperWorkWaitingNeedsShowsWaitingThenRunning(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	at := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	work := []store.KeeperWork{
		{Kind: store.KeeperWorkCIFix, TaskID: "g1/a", State: store.KeeperWorkRunning, ClaimedAt: at,
			Waiting: "waiting for an agent slot: held by g1/b"},
	}
	check := func(want string) {
		t.Helper()
		got, err := Compute(f.ctx, f.s, Options{Base: "main", KeeperWork: work})
		if err != nil {
			t.Fatal(err)
		}
		ks := keeperItems(got)
		if len(ks) != 1 || len(ks[0].KeeperWork) != 1 || ks[0].KeeperWork[0] != want {
			t.Fatalf("items = %+v, want KeeperWork [%q]", got, want)
		}
	}
	check("waiting: CI fixer for g1/a (waiting for an agent slot: held by g1/b)")
	work[0].StartedAt = at.Add(time.Minute)
	check("running: CI fixer for g1/a")
}
