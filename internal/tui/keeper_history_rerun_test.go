package tui

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func TestKeeperHistoryShowsUnreachableCIRerunWithItsFailedTest(t *testing.T) {
	t.Parallel()
	snap := snapshot{KeeperActions: map[string][]store.KeeperAction{"g1": {
		{At: khAt(21, 9), Kind: store.KeeperActionCIRerun, TaskID: "g1/a", PR: "https://x/pull/1205",
			Detail: "0123456789abcdef", Checks: []string{"e2e"}, Reason: store.CIRerunReasonUnreachable},
	}}}
	got := keeperHistory(snap, "g1", khAt(22, 0))
	want := []string{"Keeper", "  21:09 CI red on e2e, not reachable from this change: re-running CI"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("history:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestKeeperHistoryShowsKnownFlakyAndFixNothingCIReruns(t *testing.T) {
	t.Parallel()
	snap := snapshot{KeeperActions: map[string][]store.KeeperAction{"g1": {
		{At: khAt(21, 12), Kind: store.KeeperActionCIRerun, TaskID: "g1/a", PR: "https://x/pull/1205",
			Detail: "0123456789abcdef", Reason: store.CIRerunReasonFixNothing},
		{At: khAt(21, 10), Kind: store.KeeperActionCIRerun, TaskID: "g1/a", PR: "https://x/pull/1205",
			Detail: "0123456789abcdef", Checks: []string{"unit", "lint"}, Reason: store.CIRerunReasonKnownFlaky},
	}}}
	got := keeperHistory(snap, "g1", khAt(22, 0))
	want := []string{
		"Keeper",
		"  21:12 re-running CI after the fixer found nothing",
		"  21:10 CI red on unit, lint, known flaky: re-running CI",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("history:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestKeeperHistoryKeepsCIRerunsWithDifferentReasonsOnSeparateLines(t *testing.T) {
	t.Parallel()
	snap := snapshot{KeeperActions: map[string][]store.KeeperAction{"g1": {
		{At: khAt(21, 9), Kind: store.KeeperActionCIRerun, TaskID: "g1/b", PR: "https://x/pull/1206",
			Detail: "s2", Checks: []string{"lint"}, Reason: store.CIRerunReasonKnownFlaky},
		{At: khAt(21, 9), Kind: store.KeeperActionCIRerun, TaskID: "g1/a", PR: "https://x/pull/1205",
			Detail: "s1", Checks: []string{"e2e"}, Reason: store.CIRerunReasonUnreachable},
	}}}
	got := keeperHistory(snap, "g1", khAt(22, 0))
	want := []string{
		"Keeper",
		"  21:09 CI red on lint, known flaky: re-running CI",
		"  21:09 CI red on e2e, not reachable from this change: re-running CI",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("history:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestKeeperHistoryShowsCancelledRunCIRerunWithItsOwnText(t *testing.T) {
	t.Parallel()
	snap := snapshot{KeeperActions: map[string][]store.KeeperAction{"g1": {
		{At: khAt(21, 9), Kind: store.KeeperActionCIRerun, TaskID: "g1/a", PR: "https://x/pull/1205",
			Detail: "0123456789abcdef", Checks: []string{"ci"}, Reason: store.CIRerunReasonCancelled},
	}}}
	got := keeperHistory(snap, "g1", khAt(22, 0))
	want := []string{"Keeper", "  21:09 CI run cancelled (ci): re-running CI"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("history:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
