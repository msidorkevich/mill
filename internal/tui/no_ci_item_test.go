package tui

import (
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/needs"
)

// noCIItems are the Needs-you items of actStore with a no-ci item for g1/v.
func noCIItems() []needs.Item {
	return append(actItems(),
		needs.Item{Kind: needs.KindNoCI, GoalID: "g1", TaskID: "g1/v", Title: "V",
			What: "no CI run since the push at abc1234 (45m)", Command: "mill task republish g1/v"})
}

// noCISelect moves the Needs you selection to the item of kind, the first one of that kind.
func noCISelect(t *testing.T, r *actRig, kind string) {
	t.Helper()
	items := noCIItems()
	r.items.Store(&items)
	asyncSettle(r.m, r.m.poll()) // Needs changed without a store write: a tick would not recompute it
	press(r.m, "tab", "tab")
	for range len(r.m.needs.items) {
		if _, it := r.m.needs.selected(); it.Kind == kind {
			return
		}
		press(r.m, "down")
	}
	t.Fatalf("no %s item in the Needs you pane", kind)
}

func TestNoCIItemShowsInNeedsYouPane(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	noCISelect(t, r, needs.KindNoCI)
	if v := screen(r.m); !strings.Contains(v, "no CI run since the push") {
		t.Errorf("the Needs you pane lacks the no-ci item:\n%s", v)
	}
}

func TestNoCIItemRepublishKeyRunsTaskRepublish(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	noCISelect(t, r, needs.KindNoCI)
	drain(r.m, press(r.m, republishKey))
	if got := starts(r.f); len(got) != 1 || !slices.Equal(got[0], []string{"task", "republish", "g1/v"}) {
		t.Errorf("starts = %q, want [[task republish g1/v]]", got)
	}
}

func TestNoCIItemRepublishKeyRefusesOtherNeedsItem(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	noCISelect(t, r, needs.KindApproveTask)
	drain(r.m, press(r.m, republishKey))
	if got := starts(r.f); len(got) != 0 {
		t.Errorf("starts = %q, want none", got)
	}
	if got := actStatus(r.m); !strings.HasPrefix(got, "✗ republish ") {
		t.Errorf("status line = %q, want a refusal starting \"✗ republish \"", got)
	}
}

func TestNoCIItemRepublishKeyIsInTheHelp(t *testing.T) {
	t.Parallel()
	if !strings.Contains(helpText, "    "+republishKey+" ") || !strings.Contains(helpText, "mill task republish") {
		t.Errorf("the help lacks the %s key:\n%s", republishKey, helpText)
	}
}
