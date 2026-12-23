package cli

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// uncoveredRepo is a repository whose goal g1 has only blocked tasks whose block clears by
// itself (the machine slept): unfinished work that only a live `mill run` carries on.
func uncoveredRepo(t *testing.T) string {
	t.Helper()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	s := openTestStore(t, root)
	for _, id := range []string{"g1/a", "g1/b", "g1/c"} {
		setStatus(t, root, id, store.TaskBlocked)
		if err := s.SetBlockClear(context.Background(), id, store.BlockClear{Kind: store.ClearSlept, Free: true}); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestNeedsListsUncoveredGoalWithoutLiveRun(t *testing.T) {
	t.Parallel()
	root := uncoveredRepo(t)
	if got, want := needsKinds(t, root, "g1"), []string{needs.KindUncovered}; !reflect.DeepEqual(filterKind(got, needs.KindUncovered), want) {
		t.Fatalf("kinds = %v, want one %s item", got, needs.KindUncovered)
	}
	r := run(t, root, nil, "needs")
	if r.code != ExitOK || !strings.Contains(r.stdout, "g1 — unfinished work and no live mill run covers this goal  ->  mill run g1 --retry-blocked\n") {
		t.Fatalf("needs = %+v, want the uncovered item with its run command", r)
	}
}

func TestNeedsListsNoUncoveredGoalWhileLiveRunCoversIt(t *testing.T) {
	t.Parallel()
	root := uncoveredRepo(t)
	holdScopedRunLock(t, root, runlock.Scope{Goal: "g1"})
	if got := needsKinds(t, root, "g1"); len(filterKind(got, needs.KindUncovered)) != 0 {
		t.Fatalf("kinds = %v, want no %s item while a live run covers g1", got, needs.KindUncovered)
	}
}

// filterKind keeps the kinds equal to kind.
func filterKind(kinds []string, kind string) []string {
	var out []string
	for _, k := range kinds {
		if k == kind {
			out = append(out, k)
		}
	}
	return out
}
