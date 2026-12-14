package tui

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/needs"
)

func runGoalItems() []needs.Item {
	return append(actItems(),
		needs.Item{Kind: needs.KindRunGoal, GoalID: "g1", Title: "Actions", What: "run the goal", Command: "mill run g1", Key: "R"},
		needs.Item{Kind: needs.KindMerge, GoalID: "g1", TaskID: "g1/v", What: "review and merge PR #514 first",
			PRURL: "https://example.com/o/r/pull/514", Key: "m"})
}

func runGoalSelect(t *testing.T, r *actRig, kind string) {
	t.Helper()
	items := runGoalItems()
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

func TestRunGoalKeyStartsDetachedRunFromNeedsItem(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	runGoalSelect(t, r, needs.KindRunGoal)
	drain(r.m, press(r.m, "R"))
	got := detachedStarts(r.f)
	want := filepath.Join(r.m.opts.Paths.Root, ".mill", "runs", "g1-run.log")
	if len(got) != 1 || !slices.Equal(got[0].Args, []string{"run", "g1"}) || got[0].LogPath != want {
		t.Errorf("detached starts = %+v, want one of run g1 logging to %s", got, want)
	}
	if s := starts(r.f); len(s) != 0 {
		t.Errorf("starts = %q, want none", s)
	}
}

func TestRunGoalKeyRefusesOtherNeedsItem(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	runGoalSelect(t, r, needs.KindMerge)
	drain(r.m, press(r.m, "R"))
	if got := starts(r.f); len(got) != 0 {
		t.Errorf("starts = %q, want none", got)
	}
	if got := detachedStarts(r.f); len(got) != 0 {
		t.Errorf("detached starts = %+v, want none", got)
	}
	if got := actStatus(r.m); !strings.HasPrefix(got, "✗ run g1: ") {
		t.Errorf("status line = %q, want a refusal starting \"✗ run g1: \"", got)
	}
}

func TestNeedsPaneShowsMergePRURL(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	runGoalSelect(t, r, needs.KindMerge)
	if v := screen(r.m); !strings.Contains(v, "https://example.com/o/r/pull/514") {
		t.Errorf("the Needs you pane lacks the PR URL:\n%s", v)
	}
}
