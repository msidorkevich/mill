package tui

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

func khAt(h, m int) time.Time { return time.Date(2026, 1, 2, h, m, 0, 0, time.UTC) }

func TestKeeperHistoryGroupsSameKindInSameMinuteNewestFirst(t *testing.T) {
	t.Parallel()
	snap := snapshot{KeeperActions: map[string][]store.KeeperAction{"g1": {
		{At: khAt(21, 15), Kind: store.KeeperActionMarkedReady, TaskID: "g1/a", PR: "https://x/pull/1205"},
		{At: khAt(21, 10), Kind: store.KeeperActionGateDeferred, TaskID: "g1/b"},
		{At: khAt(21, 9), Kind: store.KeeperActionGateReused, TaskID: "g1/a"},
		{At: khAt(21, 9), Kind: store.KeeperActionRepublished, TaskID: "g1/b", PR: "https://x/pull/1206"},
		{At: khAt(21, 9), Kind: store.KeeperActionRepublished, TaskID: "g1/a", PR: "https://x/pull/1205"},
		{At: khAt(21, 9), Kind: store.KeeperActionRestacked, TaskID: "g1/b", Detail: "39fc0e08aabbccdd"},
		{At: khAt(21, 9), Kind: store.KeeperActionRestacked, TaskID: "g1/a", Detail: "39fc0e08aabbccdd"},
	}}}
	got := keeperHistory(snap, "g1", khAt(22, 0))
	want := []string{
		"Keeper",
		"  21:15 marked ready #1205",
		"  21:10 gate deferred to CI for g1/b",
		"  21:09 gate reused for g1/a",
		"  21:09 re-published #1205, #1206",
		"  21:09 restacked 2 onto 39fc0e08",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("history:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestKeeperHistoryNamesEveryActionKind(t *testing.T) {
	t.Parallel()
	for kind, want := range map[string]string{
		store.KeeperActionLanded:        "landed g1/a",
		store.KeeperActionCIFixStarted:  "CI fix started for g1/a",
		store.KeeperActionCIFixFinished: "CI fix finished for g1/a",
	} {
		snap := snapshot{KeeperActions: map[string][]store.KeeperAction{"g1": {{At: khAt(8, 5), Kind: kind, TaskID: "g1/a"}}}}
		got := keeperHistory(snap, "g1", khAt(9, 0))
		if len(got) != 2 || got[1] != "  08:05 "+want {
			t.Errorf("%s: history = %q, want line %q", kind, got, want)
		}
	}
}

func TestKeeperHistoryShowsLocalTimeOfTheClock(t *testing.T) {
	t.Parallel()
	loc := time.FixedZone("x", 2*3600)
	got := keeperHistory(snapshot{KeeperActions: map[string][]store.KeeperAction{"g1": {{At: khAt(21, 9), Kind: store.KeeperActionLanded, TaskID: "g1/a"}}}},
		"g1", khAt(22, 0).In(loc))
	if len(got) != 2 || got[1] != "  23:09 landed g1/a" {
		t.Fatalf("history = %q, want local time 23:09", got)
	}
}

func TestKeeperHistoryShowsOnlySelectedGoalAndAtMostEightLines(t *testing.T) {
	t.Parallel()
	var many []store.KeeperAction
	for i := 0; i < 20; i++ {
		many = append(many, store.KeeperAction{At: khAt(12, 59-i), Kind: store.KeeperActionLanded, TaskID: "g1/a"})
	}
	snap := snapshot{KeeperActions: map[string][]store.KeeperAction{
		"g1": many,
		"g2": {{At: khAt(13, 0), Kind: store.KeeperActionLanded, TaskID: "g2/z"}},
	}}
	got := keeperHistory(snap, "g1", khAt(14, 0))
	if len(got) != 1+keeperHistoryLines {
		t.Fatalf("got %d rows, want heading and %d lines: %q", len(got), keeperHistoryLines, got)
	}
	if strings.Contains(strings.Join(got, "\n"), "g2/z") {
		t.Fatalf("history shows another goal's action: %q", got)
	}
}

func TestKeeperHistoryShowsReadErrorAsOneRow(t *testing.T) {
	t.Parallel()
	snap := snapshot{KeeperActionsErr: errors.New("disk on fire")}
	got := keeperHistory(snap, "g1", khAt(9, 0))
	if len(got) != 1 || !strings.HasPrefix(got[0], "✗ ") || !strings.Contains(got[0], "disk on fire") {
		t.Fatalf("rows = %q, want one ✗ row with the error", got)
	}
}

func TestKeeperHistoryAppearsInTasksPane(t *testing.T) {
	t.Parallel()
	snap := snapshot{
		Goals: []store.Goal{{ID: "g1", Status: "approved"}},
		Tasks: map[string][]goalTask{"g1": {{Task: store.Task{ID: "g1/a", Status: "queued"}}}},
		KeeperActions: map[string][]store.KeeperAction{"g1": {
			{At: khAt(21, 9), Kind: store.KeeperActionGateReused, TaskID: "g1/a"}}},
	}
	p := newTasksPane(project.Paths{}, false)
	p.set(snap, "g1")
	out := p.View(100, 20, khAt(22, 0))
	if !strings.Contains(out, "21:09 gate reused for g1/a") {
		t.Fatalf("pane lacks the keeper history:\n%s", out)
	}
}
