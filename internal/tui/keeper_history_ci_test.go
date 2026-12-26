package tui

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func TestKeeperHistoryShowsCIRedWithItsFailedChecks(t *testing.T) {
	t.Parallel()
	snap := snapshot{KeeperActions: map[string][]store.KeeperAction{"g1": {
		{At: khAt(21, 9), Kind: store.KeeperActionCIRed, TaskID: "g1/a", PR: "https://x/pull/1205",
			Detail: "0123456789abcdef", Checks: []string{"unit"}},
		{At: khAt(21, 8), Kind: store.KeeperActionCIRed, TaskID: "g1/b", PR: "https://x/pull/1206",
			Detail: "fedcba9876543210"},
	}}}
	got := keeperHistory(snap, "g1", khAt(22, 0))
	want := []string{
		"Keeper",
		"  21:09 CI red at 01234567: unit",
		"  21:08 CI red at fedcba98: checks",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("history:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestKeeperHistoryCIRedNamesSubjectsWhenSeveralAndAllChecks(t *testing.T) {
	t.Parallel()
	snap := snapshot{KeeperActions: map[string][]store.KeeperAction{"g1": {
		{At: khAt(21, 9), Kind: store.KeeperActionCIRed, TaskID: "g1/b", PR: "https://x/pull/1206",
			Detail: "0123456789abcdef", Checks: []string{"lint"}},
		{At: khAt(21, 9), Kind: store.KeeperActionCIRed, TaskID: "g1/a", PR: "https://x/pull/1205",
			Detail: "0123456789abcdef", Checks: []string{"unit", "lint"}},
	}}}
	got := keeperHistory(snap, "g1", khAt(22, 0))
	want := []string{"Keeper", "  21:09 CI red at 01234567 for #1205, #1206: unit, lint"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("history:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestKeeperHistoryShowsStaleBaseRetestOnNewMaster(t *testing.T) {
	t.Parallel()
	snap := snapshot{KeeperActions: map[string][]store.KeeperAction{"g1": {
		{At: khAt(21, 9), Kind: store.KeeperActionCIStaleBase, TaskID: "g1/a", PR: "https://x/pull/1205",
			Detail: "fedcba9876543210"},
	}}}
	got := keeperHistory(snap, "g1", khAt(22, 0))
	if len(got) != 2 || got[1] != "  21:09 re-testing #1205 on the new master (fedcba98)" {
		t.Fatalf("history = %q, want the re-testing line", got)
	}
}

func TestKeeperHistoryShowsFailedCIFixWithItsOutcome(t *testing.T) {
	t.Parallel()
	snap := snapshot{KeeperActions: map[string][]store.KeeperAction{"g1": {
		{At: khAt(21, 9), Kind: store.KeeperActionCIFixFailed, TaskID: "g1/a", PR: "https://x/pull/1205",
			Detail: "tests still red"},
	}}}
	got := keeperHistory(snap, "g1", khAt(22, 0))
	if len(got) != 2 || got[1] != "  21:09 CI fix failed for #1205: tests still red" {
		t.Fatalf("history = %q, want the failed CI fix line", got)
	}
}

func TestKeeperHistoryCIFixStartIsRunningOnlyWhileNewestForItsTask(t *testing.T) {
	t.Parallel()
	snap := snapshot{KeeperActions: map[string][]store.KeeperAction{"g1": {
		{At: khAt(21, 20), Kind: store.KeeperActionCIFixStarted, TaskID: "g1/b", PR: "https://x/pull/1206"},
		{At: khAt(21, 10), Kind: store.KeeperActionCIFixFinished, TaskID: "g1/a", PR: "https://x/pull/1205"},
		{At: khAt(21, 5), Kind: store.KeeperActionCIFixStarted, TaskID: "g1/a", PR: "https://x/pull/1205"},
	}}}
	got := keeperHistory(snap, "g1", khAt(22, 0))
	want := []string{
		"Keeper",
		"  21:20 CI fix running for #1206",
		"  21:10 CI fix finished for #1205",
		"  21:05 CI fix started for #1205",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("history:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestKeeperHistoryCIFixStartShowsRunningWhenNewest(t *testing.T) {
	t.Parallel()
	snap := snapshot{KeeperActions: map[string][]store.KeeperAction{"g1": {
		{At: khAt(21, 9), Kind: store.KeeperActionCIFixStarted, TaskID: "g1/a", PR: "https://x/pull/1205"},
	}}}
	got := keeperHistory(snap, "g1", khAt(22, 0))
	if len(got) != 2 || got[1] != "  21:09 CI fix running for #1205" {
		t.Fatalf("history = %q, want the running line", got)
	}
}
