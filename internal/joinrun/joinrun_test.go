package joinrun

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

func newStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// approvedGoal creates an approved goal with one task named after it.
func approvedGoal(t *testing.T, s *store.Store) string {
	t.Helper()
	ctx := context.Background()
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	id := "t" + g.ID
	p := plan.Plan{Goal: "goal", Assumptions: []string{}, Tasks: []taskspec.Spec{{ID: id, Title: id, Kind: "implement", Spec: "do " + id,
		Acceptance: []string{"works"}, Checks: []string{"go test ./x/"}, Owns: []string{id + ".go"}, Size: "S", DependsOn: []string{}}}}
	if err := s.ApproveGoal(ctx, g.ID, p); err != nil {
		t.Fatal(err)
	}
	return g.ID
}

func hold(t *testing.T, sc runlock.Scope) (project.Paths, *runlock.Lock) {
	t.Helper()
	paths := project.Paths{RunLock: filepath.Join(t.TempDir(), "run.lock")}
	l, err := runlock.AcquireScoped(paths.RunLock, sc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Release() })
	return paths, l
}

func requests(t *testing.T, s *store.Store, runID string) []store.GoalRunRequest {
	t.Helper()
	r, err := s.GoalRunRequests(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestJoinRunFreeWhenNoRunHoldsLock(t *testing.T) {
	s := newStore(t)
	g := approvedGoal(t, s)
	paths := project.Paths{RunLock: filepath.Join(t.TempDir(), "run.lock")}
	o, err := Request(context.Background(), s, paths, g)
	if err != nil || o.Kind != Free {
		t.Fatalf("Request = %+v, %v; want Free", o, err)
	}
}

func TestJoinRunCoveredByRunOfEveryGoalTheGoalItselfAndJoinedGoal(t *testing.T) {
	s := newStore(t)
	g := approvedGoal(t, s)
	for name, sc := range map[string]runlock.Scope{
		"all":    {},
		"itself": {Goal: g},
		"joined": {Goal: "other", Joined: []string{g}},
	} {
		t.Run(name, func(t *testing.T) {
			paths, l := hold(t, sc)
			o, err := Request(context.Background(), s, paths, g)
			if err != nil || o.Kind != Covered || o.Pid == 0 {
				t.Fatalf("Request = %+v, %v; want Covered with pid", o, err)
			}
			if len(requests(t, s, l.RunID())) != 0 {
				t.Fatal("a covered goal recorded a request")
			}
		})
	}
}

func TestJoinRunTaskHeldWhenHolderRunsOneTask(t *testing.T) {
	s := newStore(t)
	g := approvedGoal(t, s)
	paths, l := hold(t, runlock.Scope{Task: "g1/x"})
	o, err := Request(context.Background(), s, paths, g)
	if err != nil || o.Kind != TaskHeld || o.Scope.Task != "g1/x" {
		t.Fatalf("Request = %+v, %v; want TaskHeld", o, err)
	}
	if len(requests(t, s, l.RunID())) != 0 {
		t.Fatal("TaskHeld recorded a request")
	}
}

func TestJoinRunRequestedRecordsOneRowUnderHolderRunID(t *testing.T) {
	s := newStore(t)
	g := approvedGoal(t, s)
	paths, l := hold(t, runlock.Scope{Goal: "g-other"})
	o, err := Request(context.Background(), s, paths, g)
	if err != nil || o.Kind != Requested {
		t.Fatalf("Request = %+v, %v; want Requested", o, err)
	}
	r := requests(t, s, l.RunID())
	if len(r) != 1 || r[0].GoalID != g || r[0].RunID != l.RunID() {
		t.Fatalf("requests = %+v; want one for %s under %s", r, g, l.RunID())
	}
	line := RequestedLine(o, g)
	for _, want := range []string{"goal " + g + " requested", "mill run g-other", "pid ", "mill watch"} {
		if !strings.Contains(line, want) {
			t.Fatalf("RequestedLine %q lacks %q", line, want)
		}
	}
}

func TestJoinRunRefusedDraftGoalWithCheckGoalText(t *testing.T) {
	s := newStore(t)
	g, err := s.CreateGoal(context.Background(), "draft", nil)
	if err != nil {
		t.Fatal(err)
	}
	paths, l := hold(t, runlock.Scope{Goal: "g-other"})
	o, err := Request(context.Background(), s, paths, g.ID)
	if err != nil || o.Kind != Refused {
		t.Fatalf("Request = %+v, %v; want Refused", o, err)
	}
	want := scheduler.CheckGoal(context.Background(), s, g.ID).Error()
	if o.Reason != want {
		t.Fatalf("Reason = %q, want %q", o.Reason, want)
	}
	if len(requests(t, s, l.RunID())) != 0 {
		t.Fatal("a refused goal recorded a request")
	}
}

func TestJoinRunRefusedWhenNothingToRun(t *testing.T) {
	s := newStore(t)
	g := approvedGoal(t, s)
	ctx := context.Background()
	tasks, err := s.GoalTasks(ctx, g)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("GoalTasks = %v, %v", tasks, err)
	}
	storetest.SetStatus(t, s, tasks[0].ID, "failed")
	paths, l := hold(t, runlock.Scope{Goal: "g-other"})
	o, err := Request(ctx, s, paths, g)
	if err != nil || o.Kind != Refused || !strings.HasPrefix(o.Reason, "nothing to run: ") {
		t.Fatalf("Request = %+v, %v; want Refused with a stop line", o, err)
	}
	if len(requests(t, s, l.RunID())) != 0 {
		t.Fatal("a refused goal recorded a request")
	}
}

func TestJoinRunErrorOnUnreadableLockRecordsNothing(t *testing.T) {
	s := newStore(t)
	g := approvedGoal(t, s)
	// A lock path below a regular file cannot be opened: neither free nor held.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	paths := project.Paths{RunLock: filepath.Join(file, "run.lock")}
	o, err := Request(context.Background(), s, paths, g)
	if err == nil {
		t.Fatalf("Request = %+v, nil; want an error", o)
	}
	if rows, err := s.GoalRunRequests(context.Background(), ""); err != nil || len(rows) != 0 {
		t.Fatalf("requests = %v, %v; want none", rows, err)
	}
}

func TestJoinRunEndingWhenHolderClosedItsRun(t *testing.T) {
	s := newStore(t)
	g := approvedGoal(t, s)
	paths, l := hold(t, runlock.Scope{Goal: "g-other", Joined: []string{"g-more"}})
	if _, err := s.CloseGoalRun(context.Background(), l.RunID()); err != nil {
		t.Fatal(err)
	}
	o, err := Request(context.Background(), s, paths, g)
	if err != nil || o.Kind != Ending {
		t.Fatalf("Request = %+v, %v; want Ending", o, err)
	}
	if len(requests(t, s, l.RunID())) != 0 {
		t.Fatal("Ending recorded a request")
	}
	line := EndingLine(o, g)
	for _, want := range []string{"mill run g-other + g-more", "pid ", "finishing", "mill run " + g} {
		if !strings.Contains(line, want) {
			t.Fatalf("EndingLine %q lacks %q", line, want)
		}
	}
}

func TestJoinRunHolderCmd(t *testing.T) {
	for _, c := range []struct {
		sc   runlock.Scope
		want string
	}{
		{runlock.Scope{}, "mill run"},
		{runlock.Scope{Goal: "g1"}, "mill run g1"},
		{runlock.Scope{Goal: "g1", Joined: []string{"g2", "g3"}}, "mill run g1 + g2, g3"},
		{runlock.Scope{Task: "g1/a"}, "mill task run g1/a"},
	} {
		if got := HolderCmd(c.sc); got != c.want {
			t.Errorf("HolderCmd(%+v) = %q, want %q", c.sc, got, c.want)
		}
	}
}
