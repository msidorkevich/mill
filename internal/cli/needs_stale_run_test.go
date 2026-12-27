package cli

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
)

// staleRunStart is the start time of the held run; whole seconds in UTC, as the lock records it.
var staleRunStart = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

// holdStaleRunLock takes the run lock of root with scope sc and, when reason is not empty, marks
// it stale with reason, as a live `mill run` on an older binary would. The lock is held until the
// test ends.
func holdStaleRunLock(t *testing.T, root string, sc runlock.Scope, reason string) {
	t.Helper()
	lock, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, sc)
	if err != nil {
		t.Fatalf("take the run lock: %v", err)
	}
	t.Cleanup(func() {
		if err := lock.Release(); err != nil {
			t.Errorf("release the run lock: %v", err)
		}
	})
	if reason != "" {
		if err := lock.MarkStale(reason); err != nil {
			t.Fatalf("mark the run lock stale: %v", err)
		}
	}
}

// staleRunJSONItems runs mill needs --json in root and returns its items.
func staleRunJSONItems(t *testing.T, root string) []needs.Item {
	t.Helper()
	r := run(t, root, nil, "needs", "--json")
	if r.code != ExitOK {
		t.Fatalf("needs --json: %+v", r)
	}
	var doc needsDocument
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, r.stdout)
	}
	return doc.Items
}

func TestStaleRunTextNamesGoalAndStartTime(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	holdStaleRunLock(t, root, runlock.Scope{Goal: "g1", Started: staleRunStart}, "the mill binary changed")
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	want := "the run of g1 uses an older mill binary (started 2026-03-04 05:06 UTC): restart it"
	if !strings.Contains(r.stdout, want) {
		t.Fatalf("stdout has no %q:\n%s", want, r.stdout)
	}
}

func TestStaleRunJSONListsRunStaleWithReason(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	holdStaleRunLock(t, root, runlock.Scope{Goal: "g1", Started: staleRunStart}, "the mill binary changed")
	var stale []needs.Item
	for _, it := range staleRunJSONItems(t, root) {
		if it.Kind == needs.KindRunStale {
			stale = append(stale, it)
		}
	}
	if len(stale) != 1 {
		t.Fatalf("run-stale items = %+v, want one", stale)
	}
	if stale[0].Reason != "the mill binary changed" {
		t.Errorf("reason = %q, want the stale reason", stale[0].Reason)
	}
	if !strings.Contains(stale[0].What, "the run of g1 ") {
		t.Errorf("what = %q, want the goal of the run", stale[0].What)
	}
}

func TestStaleRunNotMarkedListsNoRunStaleItem(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	holdStaleRunLock(t, root, runlock.Scope{Goal: "g1", Started: staleRunStart}, "")
	for _, it := range staleRunJSONItems(t, root) {
		if it.Kind == needs.KindRunStale {
			t.Fatalf("run-stale item = %+v, want none for a run not marked stale", it)
		}
	}
}
