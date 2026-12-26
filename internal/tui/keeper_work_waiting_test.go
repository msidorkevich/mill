package tui

import (
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

func TestKeeperWorkWaitingShowsNoteFromClaim(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	snap := snapshot{
		Tasks: map[string][]goalTask{"g1": {{Task: store.Task{ID: "g1/a"}}}},
		KeeperWork: []store.KeeperWork{{Kind: store.KeeperWorkCIFix, TaskID: "g1/a", State: store.KeeperWorkRunning,
			QueuedAt: now.Add(-10 * time.Minute), ClaimedAt: now.Add(-3 * time.Minute),
			Waiting: "waiting for an agent slot: held by g1/b, g1/c"}},
	}
	got := keeperWorkRows(snap, "g1", now)
	want := "keeper work: ci-fix g1/a, waiting for an agent slot: held by g1/b, g1/c for 3m"
	if len(got) != 1 || got[0] != want {
		t.Fatalf("rows = %q, want %q", got, want)
	}
}

func TestKeeperWorkWaitingShowsRunningFromStart(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	snap := snapshot{
		Tasks: map[string][]goalTask{"g1": {{Task: store.Task{ID: "g1/a"}}}},
		KeeperWork: []store.KeeperWork{{Kind: store.KeeperWorkCIFix, TaskID: "g1/a", State: store.KeeperWorkRunning,
			ClaimedAt: now.Add(-10 * time.Minute), StartedAt: now.Add(-2 * time.Minute)}},
	}
	got := keeperWorkRows(snap, "g1", now)
	want := "keeper work: ci-fix g1/a, running for 2m"
	if len(got) != 1 || got[0] != want {
		t.Fatalf("rows = %q, want %q", got, want)
	}
}
