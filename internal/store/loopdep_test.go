package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

// setStatusVia takes a task to status through allowed transitions.
func setStatusVia(t *testing.T, s *Store, id, status string) {
	t.Helper()
	ctx := context.Background()
	task, err := s.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	path, err := TaskStatusPath(task.Status, status)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range path {
		if err := s.SetTaskStatus(ctx, id, st, "", "set by test"); err != nil {
			t.Fatal(err)
		}
	}
}

type loopDepState struct {
	deps     depsState
	statuses map[string]string
	reasons  map[string]string
}

func snapshotLoopDep(t *testing.T, s *Store, goalID string) loopDepState {
	t.Helper()
	st := loopDepState{deps: snapshotDeps(t, s, goalID), statuses: map[string]string{}, reasons: map[string]string{}}
	for _, l := range []string{"a", "b", "c", "d"} {
		task, err := s.GetTask(context.Background(), TaskID(goalID, l))
		if err != nil {
			t.Fatal(err)
		}
		st.statuses[l], st.reasons[l] = task.Status, task.Reason
	}
	return st
}

func loopDepEvents(t *testing.T, s *Store, id string) []LoopDependencyAddedData {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []LoopDependencyAddedData
	for _, e := range evs {
		if e.Kind != "loop-dependency-added" {
			continue
		}
		var d LoopDependencyAddedData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func TestAddLoopDependencyAddsEdgeReopensTaskAndRecordsEvent(t *testing.T) {
	t.Parallel()
	for _, depStatus := range []string{TaskVerified, TaskPublished, TaskCIGreen, TaskCIRed, TaskMergeable} {
		t.Run(depStatus, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s := newStore(t)
			g := depsGoal(t, s)
			c, d := TaskID(g, "c"), TaskID(g, "d")
			setStatusVia(t, s, c, TaskBlocked)
			setStatusVia(t, s, d, depStatus)
			files := []string{"x.go", "y_test.go"}
			if err := s.AddLoopDependency(ctx, c, d, files, "loop fixed by d"); err != nil {
				t.Fatal(err)
			}
			deps, err := s.TaskDeps(ctx, c)
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{TaskID(g, "b"), TaskID(g, "a"), d}; !reflect.DeepEqual(deps, want) {
				t.Errorf("deps = %v, want %v", deps, want)
			}
			task, err := s.GetTask(ctx, c)
			if err != nil {
				t.Fatal(err)
			}
			if task.Status != TaskPending || task.Reason != "loop fixed by d" {
				t.Errorf("task = %s %q, want pending %q", task.Status, task.Reason, "loop fixed by d")
			}
			evs := loopDepEvents(t, s, c)
			want := []LoopDependencyAddedData{{Dependency: d, Files: files}}
			if !reflect.DeepEqual(evs, want) {
				t.Errorf("loop-dependency-added events = %+v, want %+v", evs, want)
			}
		})
	}
}

func TestAddLoopDependencySecondCallReturnsUsedAndChangesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := depsGoal(t, s)
	c, d := TaskID(g, "c"), TaskID(g, "d")
	setStatusVia(t, s, c, TaskBlocked)
	setStatusVia(t, s, d, TaskVerified)
	if err := s.AddLoopDependency(ctx, c, d, []string{"x.go"}, "first"); err != nil {
		t.Fatal(err)
	}
	setStatusVia(t, s, c, TaskBlocked)
	before := snapshotLoopDep(t, s, g)
	err := s.AddLoopDependency(ctx, c, d, []string{"x.go"}, "second")
	if !errors.Is(err, ErrLoopDependencyUsed) {
		t.Fatalf("err = %v, want ErrLoopDependencyUsed", err)
	}
	if after := snapshotLoopDep(t, s, g); !reflect.DeepEqual(after, before) {
		t.Errorf("state changed:\n%+v\nwant\n%+v", after, before)
	}
	if n := len(loopDepEvents(t, s, c)); n != 1 {
		t.Errorf("%d loop-dependency-added events, want 1", n)
	}
}

func TestAddLoopDependencyRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(t *testing.T, s *Store, g string) (task, dep string)
		want  error
	}{
		{"cycle", func(t *testing.T, s *Store, g string) (string, string) {
			// c depends on a, so a depending on c is a cycle.
			setStatusVia(t, s, TaskID(g, "a"), TaskBlocked)
			setStatusVia(t, s, TaskID(g, "c"), TaskVerified)
			return TaskID(g, "a"), TaskID(g, "c")
		}, ErrDependencyCycle},
		{"dependency pending", func(t *testing.T, s *Store, g string) (string, string) {
			setStatusVia(t, s, TaskID(g, "c"), TaskBlocked)
			return TaskID(g, "c"), TaskID(g, "d")
		}, ErrLoopDependencyNotDone},
		{"dependency blocked", func(t *testing.T, s *Store, g string) (string, string) {
			setStatusVia(t, s, TaskID(g, "c"), TaskBlocked)
			setStatusVia(t, s, TaskID(g, "d"), TaskBlocked)
			return TaskID(g, "c"), TaskID(g, "d")
		}, ErrLoopDependencyNotDone},
		{"dependency in another goal", func(t *testing.T, s *Store, g string) (string, string) {
			other := depsGoal(t, s)
			setStatusVia(t, s, TaskID(g, "c"), TaskBlocked)
			setStatusVia(t, s, TaskID(other, "d"), TaskVerified)
			return TaskID(g, "c"), TaskID(other, "d")
		}, ErrLoopDependencyOtherGoal},
		{"dependency in another repository", func(t *testing.T, s *Store, g string) (string, string) {
			setStatusVia(t, s, TaskID(g, "c"), TaskBlocked)
			setStatusVia(t, s, TaskID(g, "d"), TaskVerified)
			if _, err := s.db.Exec(`UPDATE tasks SET repo_root = '/elsewhere' WHERE id = ?`, TaskID(g, "d")); err != nil {
				t.Fatal(err)
			}
			return TaskID(g, "c"), TaskID(g, "d")
		}, ErrLoopDependencyOtherRepo},
		{"task pending", func(t *testing.T, s *Store, g string) (string, string) {
			setStatusVia(t, s, TaskID(g, "d"), TaskVerified)
			return TaskID(g, "c"), TaskID(g, "d")
		}, ErrLoopDependencyNotBlocked},
		{"task failed", func(t *testing.T, s *Store, g string) (string, string) {
			setStatusVia(t, s, TaskID(g, "c"), TaskFailed)
			setStatusVia(t, s, TaskID(g, "d"), TaskVerified)
			return TaskID(g, "c"), TaskID(g, "d")
		}, ErrLoopDependencyNotBlocked},
		{"already a dependency", func(t *testing.T, s *Store, g string) (string, string) {
			setStatusVia(t, s, TaskID(g, "c"), TaskBlocked)
			setStatusVia(t, s, TaskID(g, "b"), TaskVerified)
			return TaskID(g, "c"), TaskID(g, "b")
		}, ErrLoopDependencyExists},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			g := depsGoal(t, s)
			task, dep := tc.setup(t, s, g)
			before := snapshotLoopDep(t, s, g)
			err := s.AddLoopDependency(context.Background(), task, dep, []string{"x.go"}, "reopen")
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if after := snapshotLoopDep(t, s, g); !reflect.DeepEqual(after, before) {
				t.Errorf("state changed:\n%+v\nwant\n%+v", after, before)
			}
			if n := len(loopDepEvents(t, s, task)); n != 0 {
				t.Errorf("%d loop-dependency-added events, want 0", n)
			}
		})
	}
}
