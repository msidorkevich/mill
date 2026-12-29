package cli

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// brfOpen opens a store in a temporary directory, scoped to the repository at repoRoot.
func brfOpen(t *testing.T, db, repoRoot string) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), db, store.Options{Repo: store.Repo{Root: repoRoot}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// brfRecord stores a base CI state of the given state for root.
func brfRecord(t *testing.T, s *store.Store, root, state string) {
	t.Helper()
	if _, err := s.RecordBaseCI(context.Background(), root, store.BaseCI{Branch: "main", HeadSHA: "abc", State: state}); err != nil {
		t.Fatal(err)
	}
}

// brfGoal creates a goal in s and sets it to status.
func brfGoal(t *testing.T, s *store.Store, status string) {
	t.Helper()
	g, err := s.CreateGoal(context.Background(), "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetGoalStatus(context.Background(), g.ID, status, ""); err != nil {
		t.Fatal(err)
	}
}

func brfWant(t *testing.T, s *store.Store, root string, want bool) {
	t.Helper()
	got, err := baseNeedsRefresh(context.Background(), s, root)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("baseNeedsRefresh = %v, want %v", got, want)
	}
}

func TestBaseNeedsRefreshWhenStoredStateIsRed(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "repo")
	s := brfOpen(t, filepath.Join(t.TempDir(), "mill.db"), root)
	brfRecord(t, s, root, store.BaseCIRed)
	brfWant(t, s, root, true)
}

func TestBaseNeedsRefreshFalseWhenGreenWithoutApprovedGoal(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "repo")
	s := brfOpen(t, filepath.Join(t.TempDir(), "mill.db"), root)
	brfWant(t, s, root, false) // no stored state at all
	brfRecord(t, s, root, store.BaseCIGreen)
	brfGoal(t, s, store.GoalDraft)
	brfWant(t, s, root, false)
}

func TestBaseNeedsRefreshWhenAnApprovedGoalExists(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "repo")
	s := brfOpen(t, filepath.Join(t.TempDir(), "mill.db"), root)
	brfRecord(t, s, root, store.BaseCIGreen)
	brfGoal(t, s, store.GoalApproved)
	brfWant(t, s, root, true)
}

func TestBaseNeedsRefreshIgnoresApprovedGoalsOfAnotherRepository(t *testing.T) {
	t.Parallel()
	db := filepath.Join(t.TempDir(), "mill.db")
	rootA := filepath.Join(t.TempDir(), "a")
	rootB := filepath.Join(t.TempDir(), "b")
	a := brfOpen(t, db, rootA)
	brfGoal(t, a, store.GoalApproved)
	b := brfOpen(t, db, rootB)
	brfRecord(t, b, rootB, store.BaseCIGreen)
	brfWant(t, b, rootB, false)
	brfWant(t, a, rootA, true)
}
