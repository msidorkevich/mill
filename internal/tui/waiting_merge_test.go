package tui

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/needs"
)

const waitingMergeText = "waiting: CI running at a807cbcd"

// waitingMergeRig is a model whose Needs read has a waiting merge item for g1/v next to the
// usual items.
func waitingMergeRig(t *testing.T) *actRig {
	t.Helper()
	r := actModel(t, actStore(t))
	items := append(actItems(), needs.Item{Kind: needs.KindMerge, GoalID: "g1", TaskID: "g1/v", What: waitingMergeText, Info: true})
	r.items.Store(&items)
	asyncSettle(r.m, r.m.poll())
	return r
}

func TestWaitingMergeItemIsNotInNeedsYou(t *testing.T) {
	t.Parallel()
	r := waitingMergeRig(t)
	if got, want := len(r.m.needs.items), len(actItems()); got != want {
		t.Errorf("the Needs you pane has %d items, want %d", got, want)
	}
	for _, it := range r.m.needs.items {
		if it.Kind == needs.KindMerge {
			t.Errorf("the Needs you pane lists the waiting merge item %+v", it)
		}
	}
}

func TestWaitingMergeItemShowsOnTaskRow(t *testing.T) {
	t.Parallel()
	r := waitingMergeRig(t)
	actSelectGoal(t, r, "g1")
	found := false
	for _, l := range strings.Split(screen(r.m), "\n") {
		if strings.Contains(l, waitingMergeText) {
			found = true
		}
	}
	if !found {
		t.Errorf("no Tasks pane row shows %q:\n%s", waitingMergeText, screen(r.m))
	}
}

func TestWaitingMergeKeyIsRefused(t *testing.T) {
	t.Parallel()
	r := waitingMergeRig(t)
	actSelectTask(t, r, "g1/v")
	drain(r.m, press(r.m, "m"))
	if got := starts(r.f); len(got) != 0 {
		t.Errorf("starts = %q, want none", got)
	}
	if !strings.Contains(r.m.status, waitingMergeText) {
		t.Errorf("status = %q, want it to contain %q", r.m.status, waitingMergeText)
	}
}

func TestSafeMergeItemStaysInNeedsYouWithKey(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	items := append(actItems(), needs.Item{Kind: needs.KindMerge, GoalID: "g1", TaskID: "g1/v", What: "review and merge PR #514 first", Key: "m", Mergeable: true})
	r.items.Store(&items)
	asyncSettle(r.m, r.m.poll())
	press(r.m, "tab", "tab")
	if v := screen(r.m); !strings.Contains(v, "review and merge PR #514 first [m]") {
		t.Errorf("Needs you lacks the safe merge item with its key:\n%s", v)
	}
}
