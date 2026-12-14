package tui

import (
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/needs"
)

func hookRunItems() []needs.Item {
	return append(actItems(),
		needs.Item{Kind: needs.KindHookFailed, GoalID: "g1", TaskID: "g1/p", Title: "P",
			What: "PR not opened: exit 1: gh auth required", Command: "mill hook run g1/p", Key: needs.HookRunKey})
}

func hookRunSelect(t *testing.T, r *actRig, kind string) {
	t.Helper()
	items := hookRunItems()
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

func TestHookRunKeyStartsHookRunFromPRNotOpenedItem(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	hookRunSelect(t, r, needs.KindHookFailed)
	if v := screen(r.m); !strings.Contains(v, "PR not opened") {
		t.Errorf("the Needs you pane lacks the item:\n%s", v)
	}
	drain(r.m, press(r.m, needs.HookRunKey))
	if got := starts(r.f); len(got) != 1 || !slices.Equal(got[0], []string{"hook", "run", "g1/p"}) {
		t.Errorf("starts = %q, want [[hook run g1/p]]", got)
	}
}

func TestHookRunKeyRefusesOtherNeedsItem(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	hookRunSelect(t, r, needs.KindApproveTask)
	drain(r.m, press(r.m, needs.HookRunKey))
	if got := starts(r.f); len(got) != 0 {
		t.Errorf("starts = %q, want none", got)
	}
	if got := actStatus(r.m); !strings.HasPrefix(got, "✗ hook run ") {
		t.Errorf("status line = %q, want a refusal starting \"✗ hook run \"", got)
	}
}

func TestHookRunKeyIsInTheHelp(t *testing.T) {
	t.Parallel()
	if !strings.Contains(helpText, "    "+needs.HookRunKey+" ") || !strings.Contains(helpText, "mill hook run") {
		t.Errorf("the help lacks the %s key:\n%s", needs.HookRunKey, helpText)
	}
}
