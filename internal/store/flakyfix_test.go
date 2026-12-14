package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/taskspec"
)

func flakyGoalTest(name string) FlakyName { return FlakyName{Kind: FlakyTest, Name: name} }

// flakyGoalPropose proposes a goal titled "fix" for names, seen in task t1, and checks the
// names the new goal was built for (nil when no goal may be created).
func flakyGoalPropose(t *testing.T, s *Store, wantMissing []FlakyName, names ...FlakyName) (map[FlakyName]string, string) {
	t.Helper()
	var missing []FlakyName
	goals, created, err := s.ProposeFlakyFix(context.Background(), "t1", names, func(m []FlakyName) (string, json.RawMessage, error) {
		missing = m
		return "fix", json.RawMessage(`{"goal":"fix"}`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(missing, wantMissing) {
		t.Fatalf("goal built for %v, want %v", missing, wantMissing)
	}
	if (created != "") != (wantMissing != nil) {
		t.Fatalf("created = %q, want a goal only for missing names %v", created, wantMissing)
	}
	return goals, created
}

func TestProposeFlakyFixCreatesOneGoalForTheNamesWithoutOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	a, b, c := flakyGoalTest("TestA"), flakyGoalTest("TestB"), FlakyName{Kind: FlakyCommand, Name: "TestA"}
	_, g1 := flakyGoalPropose(t, s, []FlakyName{a}, a, a)
	if goals, _ := flakyGoalPropose(t, s, nil, a); goals[a] != g1 {
		t.Fatalf("goals = %v, want TestA in %s", goals, g1)
	}
	goals, g2 := flakyGoalPropose(t, s, []FlakyName{b, c}, a, b, c)
	if want := (map[FlakyName]string{a: g1, b: g2, c: g2}); !reflect.DeepEqual(goals, want) {
		t.Fatalf("goals = %v, want %v", goals, want)
	}
	if got, err := s.FlakyFixes(ctx, g2); err != nil || !reflect.DeepEqual(got, []FlakyName{b, c}) {
		t.Fatalf("FlakyFixes(%s) = %v, %v", g2, got, err)
	}
	// The goal and its event are those CreateGoal writes.
	direct, err := s.CreateGoal(ctx, "fix", json.RawMessage(`{"goal":"fix"}`))
	if err != nil {
		t.Fatal(err)
	}
	made, err := s.GetGoal(ctx, g2)
	if err != nil {
		t.Fatal(err)
	}
	if g1 != "g1" || g2 != "g2" || direct.ID != "g3" {
		t.Errorf("goal ids = %s, %s, %s, want g1, g2, g3", g1, g2, direct.ID)
	}
	made.ID = direct.ID
	if !reflect.DeepEqual(made, direct) {
		t.Errorf("proposed goal = %+v, want it as CreateGoal stores it: %+v", made, direct)
	}
	evs := importLegacyStrings(t, s, `SELECT data FROM events WHERE kind = 'goal-created'`)
	if len(evs) != 3 || evs[1] != evs[2] {
		t.Errorf("goal-created events = %q, want three alike", evs)
	}
}

func TestProposeFlakyFixKeepsNothingWhenThePlanCannotBeBuilt(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	boom := errors.New("boom")
	_, _, err := s.ProposeFlakyFix(context.Background(), "t1", []FlakyName{flakyGoalTest("TestA")},
		func([]FlakyName) (string, json.RawMessage, error) { return "", nil, boom })
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if goals, err := s.ListGoals(context.Background()); err != nil || len(goals) != 0 {
		t.Fatalf("goals = %v, %v, want none", goals, err)
	}
}

func TestProposeFlakyFixCreatesANewGoalOnceTheOldOneIsClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := flakyGoalTest("TestA")
	approve := func(t *testing.T, s *Store, id string) {
		t.Helper()
		spec := taskspec.Spec{ID: "fix", Title: "Fix", Kind: "test", Spec: "fix it"}
		spec.ApplyDefaults()
		if err := s.ApproveGoal(ctx, id, plan.Plan{Goal: "fix", Tasks: []taskspec.Spec{spec}}); err != nil {
			t.Fatal(err)
		}
	}
	for name, closeGoal := range map[string]func(t *testing.T, s *Store, id string) error{
		"discarded": func(t *testing.T, s *Store, id string) error { return s.DeleteDraftGoal(ctx, id) },
		"landed": func(t *testing.T, s *Store, id string) error {
			approve(t, s, id)
			return s.SetGoalStatus(ctx, id, GoalLanded, "")
		},
		"all tasks dropped": func(t *testing.T, s *Store, id string) error {
			approve(t, s, id)
			flakyGoalPropose(t, s, nil, a) // approved: still open
			return s.DropTask(ctx, id+"/fix", "not needed")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			_, old := flakyGoalPropose(t, s, []FlakyName{a}, a)
			if err := closeGoal(t, s, old); err != nil {
				t.Fatal(err)
			}
			_, created := flakyGoalPropose(t, s, []FlakyName{a}, a)
			if created == old {
				t.Fatalf("the new goal has the id of the old one, %s", old)
			}
			flakyGoalPropose(t, s, nil, a)
			if got, err := s.FlakyFixes(ctx, old); err != nil || !reflect.DeepEqual(got, []FlakyName{a}) {
				t.Errorf("FlakyFixes of the closed goal = %v, %v, want TestA", got, err)
			}
		})
	}
}

func TestProposeFlakyFixFromTwoStoresCreatesOneGoal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	stores := []*Store{repoColOpen(t, path, repoColA), repoColOpen(t, path, repoColA)}
	a := flakyGoalTest("TestA")
	ids, errs := make([]string, 2), make([]error, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, s := range stores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			goals, _, err := s.ProposeFlakyFix(ctx, "t1", []FlakyName{a}, func([]FlakyName) (string, json.RawMessage, error) {
				return "fix", nil, nil
			})
			ids[i], errs[i] = goals[a], err
		}()
	}
	close(start)
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || ids[0] == "" || ids[0] != ids[1] {
		t.Fatalf("goals = %q, errors = %v; want the same goal twice", ids, errs)
	}
	if goals, err := stores[0].ListGoals(ctx); err != nil || len(goals) != 1 {
		t.Fatalf("goals = %v, %v, want one", goals, err)
	}
}

func TestCountGateFlakyOfThisRepositoryFlakyFix(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	s, other := repoColOpen(t, path, repoColA), repoColOpen(t, path, repoColB)
	for id, st := range map[string]*Store{"t1": s, "t2": other} {
		if err := st.CreateTask(ctx, taskspec.Spec{ID: id, Title: id, Kind: "docs", Spec: "x", Size: "S"}); err != nil {
			t.Fatal(err)
		}
	}
	var last int64
	for _, e := range []struct {
		task  string
		cmd   string
		tests []string
	}{
		{"t1", "make check", []string{"TestA", "TestA/x"}},
		{"t1", "make check", []string{"TestA/y"}},
		{"t2", "make check", []string{"TestA"}},
		{"t1", "make check", []string{"TestAB"}},
		{"t1", "make check", nil},
		{"t1", "make lint", []string{"TestA"}},
	} {
		d := GateFlakyData{Phase: "sync", Commands: []string{e.cmd}}
		if e.tests != nil {
			d.Tests = map[string][]string{e.cmd: e.tests}
		}
		seq, err := s.AppendEvent(ctx, "gate-flaky", "", e.task, d)
		if err != nil {
			t.Fatal(err)
		}
		last = seq
	}
	for _, c := range []struct {
		n      FlakyName
		before int64
		want   int
	}{
		{flakyGoalTest("TestA"), 0, 3},
		{flakyGoalTest("TestA"), last, 2},
		{flakyGoalTest("TestNone"), 0, 0},
		{FlakyName{FlakyCommand, "make check"}, 0, 4},
		{FlakyName{FlakyCommand, "make lint"}, last, 0},
	} {
		if got, err := s.CountGateFlaky(ctx, c.n, c.before); err != nil || got != c.want {
			t.Errorf("CountGateFlaky(%v, %d) = %d, %v, want %d", c.n, c.before, got, err, c.want)
		}
	}
}

func TestProposeFlakyFixIsPerRepository(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "mill.db")
	s, other := repoColOpen(t, path, repoColA), repoColOpen(t, path, repoColB)
	a := flakyGoalTest("TestA")
	flakyGoalPropose(t, s, []FlakyName{a}, a)
	flakyGoalPropose(t, other, []FlakyName{a}, a)
}

func TestFlakyHeldForReadsTheLatestHoldOfTheTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	if names, goals, err := s.FlakyHeldFor(ctx, "t1"); err != nil || names != nil || goals != nil {
		t.Fatalf("FlakyHeldFor without a hold = %v, %v, %v; want nothing", names, goals, err)
	}
	old := GateFlakyBlockedData{Commands: []string{"make old"}, Tests: map[string][]string{}, Goals: []string{"g1"}}
	if _, err := s.AppendEvent(ctx, "gate-flaky-blocked", "", "t1", old); err != nil {
		t.Fatal(err)
	}
	d := GateFlakyBlockedData{
		Commands: []string{"go test ./a", "go test ./b", "make lint"},
		Tests: map[string][]string{
			"go test ./a": {"TestX/sub", "TestX", "pkg:example.com/a"},
			"go test ./b": {"pkg:example.com/b"},
		},
		Goals:  []string{"g2"},
		Landed: []string{"g3"},
	}
	if _, err := s.AppendEvent(ctx, "gate-flaky-blocked", "", "t1", d); err != nil {
		t.Fatal(err)
	}
	// Another task's hold is not read.
	if _, err := s.AppendEvent(ctx, "gate-flaky-blocked", "", "t2", old); err != nil {
		t.Fatal(err)
	}
	names, goals, err := s.FlakyHeldFor(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	wantNames := []FlakyName{flakyGoalTest("TestX"), {Kind: FlakyCommand, Name: "go test ./b"}, {Kind: FlakyCommand, Name: "make lint"}}
	if !reflect.DeepEqual(names, wantNames) || !reflect.DeepEqual(goals, []string{"g2", "g3"}) {
		t.Fatalf("FlakyHeldFor = %v, %v; want %v, [g2 g3]", names, goals, wantNames)
	}
}
