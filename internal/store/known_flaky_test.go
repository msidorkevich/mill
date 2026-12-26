package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/taskspec"
)

func knownFlakyStores(t *testing.T) (s, other *Store) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	s, other = repoColOpen(t, path, repoColA), repoColOpen(t, path, repoColB)
	for id, st := range map[string]*Store{"t1": s, "t2": other} {
		if err := st.CreateTask(ctx, taskspec.Spec{ID: id, Title: id, Kind: "docs", Spec: "x", Size: "S"}); err != nil {
			t.Fatal(err)
		}
	}
	return s, other
}

func knownFlakyGate(t *testing.T, s *Store, task string, tests ...string) {
	t.Helper()
	d := GateFlakyData{Phase: "sync", Commands: []string{"make check"}, Tests: map[string][]string{"make check": tests}}
	if _, err := s.AppendEvent(context.Background(), "gate-flaky", "", task, d); err != nil {
		t.Fatal(err)
	}
}

func knownFlakyCheck(t *testing.T, s *Store, names, want []string) {
	t.Helper()
	got, err := s.KnownFlakyTests(context.Background(), names)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("KnownFlakyTests(%v) = %v, want %v", names, got, want)
	}
}

func TestKnownFlakyTestsReturnsATestOfAGateFlakyEvent(t *testing.T) {
	t.Parallel()
	s, _ := knownFlakyStores(t)
	knownFlakyGate(t, s, "t1", "TestA")
	knownFlakyCheck(t, s, []string{"TestB", "TestA"}, []string{"TestA"})
}

func TestKnownFlakyTestsReturnsATestOfACIFlakyEvent(t *testing.T) {
	t.Parallel()
	s, _ := knownFlakyStores(t)
	if _, err := s.AppendEvent(context.Background(), "ci-flaky", "", "t1", CIFlakyData{SHA: "abc", Tests: []string{"TestC"}}); err != nil {
		t.Fatal(err)
	}
	knownFlakyCheck(t, s, []string{"TestC", "TestD"}, []string{"TestC"})
}

func TestKnownFlakyTestsReturnsATestWithAFlakyFixRow(t *testing.T) {
	t.Parallel()
	s, _ := knownFlakyStores(t)
	flakyGoalPropose(t, s, []FlakyName{flakyGoalTest("TestF"), {FlakyCommand, "TestCmd"}},
		flakyGoalTest("TestF"), FlakyName{FlakyCommand, "TestCmd"})
	// A fixed command is no test.
	knownFlakyCheck(t, s, []string{"TestCmd", "TestF"}, []string{"TestF"})
}

func TestKnownFlakyTestsMatchesASubtestByItsTopLevelTest(t *testing.T) {
	t.Parallel()
	s, _ := knownFlakyStores(t)
	knownFlakyGate(t, s, "t1", "TestA/sub")
	knownFlakyCheck(t, s, []string{"TestA", "TestA/other", "TestAB"}, []string{"TestA", "TestA/other"})
}

func TestKnownFlakyTestsIgnoresAnotherRepositorysRecords(t *testing.T) {
	t.Parallel()
	s, other := knownFlakyStores(t)
	ctx := context.Background()
	knownFlakyGate(t, other, "t2", "TestG")
	if _, err := other.AppendEvent(ctx, "ci-flaky", "", "t2", CIFlakyData{Tests: []string{"TestH"}}); err != nil {
		t.Fatal(err)
	}
	flakyGoalPropose(t, other, []FlakyName{flakyGoalTest("TestI")}, flakyGoalTest("TestI"))
	knownFlakyCheck(t, s, []string{"TestG", "TestH", "TestI"}, nil)
	knownFlakyCheck(t, other, []string{"TestG", "TestH", "TestI"}, []string{"TestG", "TestH", "TestI"})
}

func TestKnownFlakyTestsKeepsTheOrderOfNamesWithoutDuplicates(t *testing.T) {
	t.Parallel()
	s, _ := knownFlakyStores(t)
	knownFlakyGate(t, s, "t1", "TestA", "TestB")
	knownFlakyCheck(t, s, []string{"TestB", "TestX", "TestA", "TestB"}, []string{"TestB", "TestA"})
	knownFlakyCheck(t, s, nil, nil)
}
