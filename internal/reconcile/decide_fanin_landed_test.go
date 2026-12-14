package reconcile_test

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/store"
)

const fanInLandedSkip = "fan-in task: its restack is planned from all its dependencies"

// fanInLandedSnap is a snapshot of dependencies a and b, of statuses sa and sb, and fan-in task
// c on base, adjusted by with.
func fanInLandedSnap(sa, sb, base string, with func(reconcile.Task) reconcile.Task) reconcile.Snapshot {
	c := with(task("c", store.TaskPublished, base, "hc", "a", "b"))
	return snap(task("a", sa, "main", "ha"), task("b", sb, "main", "hb"), c)
}

func TestDecideFanInWithAllDependenciesLandedRestacksConflictOntoBase(t *testing.T) {
	s := fanInLandedSnap(store.TaskLanded, store.TaskLanded, "main", func(c reconcile.Task) reconcile.Task {
		return withBase(c, false, []string{"x.go", "y.go"})
	})
	as := reconcile.Decide(s)
	a := find(t, as, "c")
	if a.Kind != reconcile.Restack || a.Onto != "main" || a.OntoSHA != tip || a.Landed {
		t.Fatalf("action = %+v, want a restack onto main at %s, not landed", a, tip)
	}
	if !strings.Contains(a.Reason, "x.go, y.go") {
		t.Errorf("reason = %q, want the conflict files", a.Reason)
	}
}

func TestDecideFanInWithAllDependenciesLandedLeavesCleanBranchAlone(t *testing.T) {
	for _, in := range []bool{false, true} {
		s := fanInLandedSnap(store.TaskLanded, store.TaskLanded, "main", func(c reconcile.Task) reconcile.Task {
			return withBase(c, in, nil)
		})
		if as := reconcile.Decide(s); len(as) != 0 {
			t.Errorf("base in head %v: actions = %+v, want none", in, as)
		}
	}
}

func TestDecideFanInWithAllDependenciesLandedRegatesRestackBlockedTask(t *testing.T) {
	s := fanInLandedSnap(store.TaskLanded, store.TaskLanded, "main", func(c reconcile.Task) reconcile.Task {
		c.Status, c.RestackBlockedFrom = store.TaskBlocked, store.TaskPublished
		return withBase(c, true, nil)
	})
	a := find(t, reconcile.Decide(s), "c")
	if a.Kind != reconcile.Gate || a.Onto != "main" {
		t.Fatalf("action = %+v, want a gate onto main", a)
	}
}

func TestDecideFanInWithAllDependenciesLandedBlocksReviewMergedIntoLandedParent(t *testing.T) {
	s := fanInLandedSnap(store.TaskLanded, store.TaskLanded, "main", func(c reconcile.Task) reconcile.Task {
		c.ReviewMergedInto = map[string]string{"a": "review/a"}
		return withBase(c, false, []string{"x.go"})
	})
	a := find(t, reconcile.Decide(s), "c")
	want := reconcile.MergedIntoLandedParentReason("c", "review/a", "main")
	if a.Kind != reconcile.Block || a.Reason != want {
		t.Fatalf("action = %+v, want a block with %q", a, want)
	}
}

func TestDecideFanInWithUnlandedDependencySkips(t *testing.T) {
	s := fanInLandedSnap(store.TaskLanded, store.TaskPublished, "main", func(c reconcile.Task) reconcile.Task {
		return withBase(c, false, []string{"x.go"})
	})
	a := find(t, reconcile.Decide(s), "c")
	if a.Kind != reconcile.Skip || a.Reason != fanInLandedSkip {
		t.Fatalf("action = %+v, want the fan-in skip", a)
	}
}

func TestDecideFanInOnLandedDependencyBranchSkips(t *testing.T) {
	s := fanInLandedSnap(store.TaskLanded, store.TaskLanded, "mill/a", func(c reconcile.Task) reconcile.Task {
		return withBase(c, false, []string{"x.go"})
	})
	a := find(t, reconcile.Decide(s), "c")
	if a.Kind != reconcile.Skip || a.Reason != fanInLandedSkip {
		t.Fatalf("action = %+v, want the fan-in skip", a)
	}
}
