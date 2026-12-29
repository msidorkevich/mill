package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

var (
	rmsRepoA = Repo{Root: "/work/alpha", Remote: "git@example.com:org/alpha.git"}
	rmsRepoB = Repo{Root: "/work/beta"}
)

// rmsFixture is one database file with a store scoped to repository B and an unscoped store.
// The goals named by the fields exist in repository A, or with an empty repository (the
// empty* fields).
type rmsFixture struct {
	b, all *Store
	// draftA and draftEmpty are draft goals without tasks.
	draftA, draftEmpty string
	// approvedA and approvedEmpty are approved goals with the tasks of goalPlan.
	approvedA, approvedEmpty string
}

// rmsOpen opens path scoped to repo (unscoped when repo.Root is empty).
func rmsOpen(t *testing.T, path string, repo Repo) *Store {
	t.Helper()
	s, err := Open(context.Background(), path, Options{Now: func() time.Time { return fixed }, Repo: repo})
	if err != nil {
		t.Fatalf("Open(%q): %v", repo.Root, err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// rmsSetup creates the fixture's goals and tasks in a new database.
func rmsSetup(t *testing.T) rmsFixture {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	a := rmsOpen(t, path, rmsRepoA)
	f := rmsFixture{b: rmsOpen(t, path, rmsRepoB), all: rmsOpen(t, path, Repo{})}
	for _, c := range []struct {
		s               *Store
		draft, approved *string
	}{{a, &f.draftA, &f.approvedA}, {f.all, &f.draftEmpty, &f.approvedEmpty}} {
		d, err := c.s.CreateGoal(ctx, "draft", json.RawMessage(`{"goal":"draft"}`))
		if err != nil {
			t.Fatal(err)
		}
		*c.draft = d.ID
		g, err := c.s.CreateGoal(ctx, "approved", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.s.ApproveGoal(ctx, g.ID, goalPlan()); err != nil {
			t.Fatal(err)
		}
		*c.approved = g.ID
	}
	return f
}

// rmsRows is every goal and every goal's tasks, read through the unscoped store.
type rmsRows struct {
	Goals []Goal
	Tasks map[string][]Task
}

func rmsSnapshot(t *testing.T, f rmsFixture) rmsRows {
	t.Helper()
	ctx := context.Background()
	goals, err := f.all.ListGoals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := rmsRows{Goals: goals, Tasks: map[string][]Task{}}
	for _, g := range goals {
		tasks, err := f.all.GoalTasks(ctx, g.ID)
		if err != nil {
			t.Fatal(err)
		}
		r.Tasks[g.ID] = tasks
	}
	return r
}

// TestStoreRefusesOtherRepoRows checks that a store scoped to repository B refuses to change a
// goal or task of repository A and leaves every row unchanged, while it may change a row that
// has no repository. Each case names the row of A and the row without a repository it acts on,
// so task-level methods fit the same table.
func TestStoreRefusesOtherRepoRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cases := []struct {
		name string
		kind string // "goal" or "task": the Kind of the expected *OtherRepoError
		// other and empty pick the id of the row of A and of the row without a repository.
		other, empty func(f rmsFixture) string
		call         func(s *Store, id string) error
		// readOnly marks a method that changes no row even when it succeeds.
		readOnly bool
		// unknown is an id that matches no row; "g999" when empty.
		unknown string
	}{
		{
			name:  "DeleteDraftGoal",
			kind:  "goal",
			other: func(f rmsFixture) string { return f.draftA },
			empty: func(f rmsFixture) string { return f.draftEmpty },
			call:  func(s *Store, id string) error { return s.DeleteDraftGoal(ctx, id) },
		},
		{
			name:  "UpdateGoalPlan",
			kind:  "goal",
			other: func(f rmsFixture) string { return f.draftA },
			empty: func(f rmsFixture) string { return f.draftEmpty },
			call: func(s *Store, id string) error {
				return s.UpdateGoalPlan(ctx, id, json.RawMessage(`{"goal":"changed"}`))
			},
		},
		{
			name:  "ApproveGoal",
			kind:  "goal",
			other: func(f rmsFixture) string { return f.draftA },
			empty: func(f rmsFixture) string { return f.draftEmpty },
			call:  func(s *Store, id string) error { return s.ApproveGoal(ctx, id, goalPlan()) },
		},
		{
			name:  "SetGoalStatus",
			kind:  "goal",
			other: func(f rmsFixture) string { return f.approvedA },
			empty: func(f rmsFixture) string { return f.approvedEmpty },
			call:  func(s *Store, id string) error { return s.SetGoalStatus(ctx, id, GoalBlocked, "changed") },
		},
		{
			name:  "UpdateTaskSpec",
			kind:  "task",
			other: func(f rmsFixture) string { return f.approvedA + "/a" },
			empty: func(f rmsFixture) string { return f.approvedEmpty + "/a" },
			call: func(s *Store, id string) error {
				sp := spec("a")
				sp.ID = id
				sp.Spec = "changed"
				return s.UpdateTaskSpec(ctx, sp)
			},
		},
		{
			name:    "UpdateGoalTaskSpec",
			kind:    "task",
			other:   func(f rmsFixture) string { return f.approvedA + "/a" },
			empty:   func(f rmsFixture) string { return f.approvedEmpty + "/a" },
			unknown: "g999/a",
			call: func(s *Store, id string) error {
				sp := spec("a")
				sp.Spec = "changed"
				return s.UpdateGoalTaskSpec(ctx, id, sp)
			},
		},
		{
			name:     "GoalOpsList",
			kind:     "goal",
			other:    func(f rmsFixture) string { return f.approvedA },
			empty:    func(f rmsFixture) string { return f.approvedEmpty },
			readOnly: true,
			call: func(s *Store, id string) error {
				entries, _, err := s.GoalOpsList(ctx, id)
				if err != nil && entries != nil {
					return fmt.Errorf("GoalOpsList(%s) returned %d entries with error %w", id, len(entries), err)
				}
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/other repository", func(t *testing.T) {
			t.Parallel()
			f := rmsSetup(t)
			id := tc.other(f)
			before := rmsSnapshot(t, f)
			err := tc.call(f.b, id)
			var other *OtherRepoError
			if !errors.As(err, &other) {
				t.Fatalf("%s(%s) from repository B = %v, want *OtherRepoError", tc.name, id, err)
			}
			if other.Kind != tc.kind || other.ID != id || other.Root != rmsRepoA.Root {
				t.Errorf("error = %+v, want %s %s of %s", other, tc.kind, id, rmsRepoA.Root)
			}
			if after := rmsSnapshot(t, f); !reflect.DeepEqual(after, before) {
				t.Errorf("rows changed after the refused %s:\nbefore %+v\nafter  %+v", tc.name, before, after)
			}
		})
		t.Run(tc.name+"/empty repository", func(t *testing.T) {
			t.Parallel()
			f := rmsSetup(t)
			id := tc.empty(f)
			before := rmsSnapshot(t, f)
			if err := tc.call(f.b, id); err != nil {
				t.Fatalf("%s(%s) of a row without a repository from repository B: %v", tc.name, id, err)
			}
			if after := rmsSnapshot(t, f); !tc.readOnly && reflect.DeepEqual(after, before) {
				t.Errorf("%s(%s) succeeded but changed no row", tc.name, id)
			}
		})
		t.Run(tc.name+"/unscoped", func(t *testing.T) {
			t.Parallel()
			f := rmsSetup(t)
			id := tc.other(f)
			if err := tc.call(f.all, id); err != nil {
				t.Fatalf("%s(%s) of repository A from an unscoped store: %v", tc.name, id, err)
			}
		})
		t.Run(tc.name+"/unknown id", func(t *testing.T) {
			t.Parallel()
			f := rmsSetup(t)
			unknown := tc.unknown
			if unknown == "" {
				unknown = "g999"
			}
			if err := tc.call(f.b, unknown); !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s(%s) = %v, want ErrNotFound", tc.name, unknown, err)
			}
		})
	}
}
