package store

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func dropGoalEvents(t *testing.T, s *Store, kind string) []Event {
	t.Helper()
	evs, err := s.Events(context.Background(), 0, 100000)
	if err != nil {
		t.Fatal(err)
	}
	var out []Event
	for _, e := range evs {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func dropGoalTaskStatus(t *testing.T, s *Store, id string) string {
	t.Helper()
	var st string
	if err := s.db.QueryRowContext(context.Background(), `SELECT status FROM tasks WHERE id = ?`, id).Scan(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestDropGoalDropsPendingAndBlockedTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := depsGoal(t, s)
	dropGoalSet(t, s, g, map[string]string{"a": TaskLanded, "b": TaskBlocked, "c": TaskPending, "d": TaskDropped})
	got, err := s.DropGoal(ctx, g, "not wanted")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{TaskID(g, "b"), TaskID(g, "c")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("dropped = %v, want %v", got, want)
	}
	for l, want := range map[string]string{"a": TaskLanded, "b": TaskDropped, "c": TaskDropped, "d": TaskDropped} {
		if st := dropGoalTaskStatus(t, s, TaskID(g, l)); st != want {
			t.Errorf("task %s = %s, want %s", l, st, want)
		}
	}
	if st, r := dropGoalState(t, s, g); st != GoalDropped || r != "not wanted" {
		t.Fatalf("goal = %s %q, want dropped %q", st, r, "not wanted")
	}
}

func TestDropGoalRecordsTaskAndGoalEvents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := depsGoal(t, s)
	dropGoalSet(t, s, g, map[string]string{"a": TaskLanded, "b": TaskBlocked, "c": TaskPending, "d": TaskDropped})
	before := len(dropGoalEvents(t, s, "task-dropped"))
	if _, err := s.DropGoal(ctx, g, "why"); err != nil {
		t.Fatal(err)
	}
	evs := dropGoalEvents(t, s, "task-dropped")[before:]
	var ids []string
	for _, e := range evs {
		var d TaskDroppedData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d.Reason != "why" || d.Status != TaskDropped {
			t.Errorf("task-dropped data = %+v", d)
		}
		ids = append(ids, e.TaskID)
	}
	if want := []string{TaskID(g, "b"), TaskID(g, "c")}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("task-dropped events for %v, want %v", ids, want)
	}
	ge := dropGoalEvents(t, s, "goal-dropped")
	if len(ge) != 1 || ge[0].GoalID != g {
		t.Fatalf("goal-dropped events = %+v, want one for %s", ge, g)
	}
	var d GoalDroppedData
	if err := json.Unmarshal(ge[0].Data, &d); err != nil || d.Reason != "why" {
		t.Fatalf("goal-dropped data = %+v, %v", d, err)
	}
}

func TestDropGoalRefusesUnlandedWorkAndChangesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, st := range []string{TaskVerified, TaskPublished, TaskCIGreen, TaskCIRed, TaskMergeable, TaskRunning, TaskFailed} {
		s := newStore(t)
		g := depsGoal(t, s)
		dropGoalSet(t, s, g, map[string]string{"a": st, "b": TaskBlocked, "c": TaskPending})
		events, err := s.Events(ctx, 0, 100000)
		if err != nil {
			t.Fatal(err)
		}
		gBefore, _ := dropGoalState(t, s, g)
		got, err := s.DropGoal(ctx, g, "r")
		if err == nil || !strings.Contains(err.Error(), TaskID(g, "a")) {
			t.Fatalf("status %s: DropGoal = %v, %v; want an error naming %s", st, got, err, TaskID(g, "a"))
		}
		for l, want := range map[string]string{"a": st, "b": TaskBlocked, "c": TaskPending} {
			if got := dropGoalTaskStatus(t, s, TaskID(g, l)); got != want {
				t.Errorf("status %s: task %s = %s, want %s", st, l, got, want)
			}
		}
		if gs, _ := dropGoalState(t, s, g); gs != gBefore {
			t.Errorf("status %s: goal = %s, want %s", st, gs, gBefore)
		}
		after, err := s.Events(ctx, 0, 100000)
		if err != nil || len(after) != len(events) {
			t.Errorf("status %s: events %d -> %d, %v; want none added", st, len(events), len(after), err)
		}
	}
}

func TestDropGoalRefusesClosedAndDraftGoals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, gs := range []string{GoalLanded, GoalDropped} {
		s := newStore(t)
		g := depsGoal(t, s)
		if _, err := s.db.ExecContext(ctx, `UPDATE goals SET status = ? WHERE id = ?`, gs, g); err != nil {
			t.Fatal(err)
		}
		if got, err := s.DropGoal(ctx, g, "r"); err == nil || !strings.Contains(err.Error(), gs) {
			t.Fatalf("goal %s: DropGoal = %v, %v; want an error naming the status", gs, got, err)
		}
		if st := dropGoalTaskStatus(t, s, TaskID(g, "b")); st == TaskDropped {
			t.Errorf("goal %s: task was dropped", gs)
		}
	}
	s := newStore(t)
	d, err := s.CreateGoal(ctx, "draft", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DropGoal(ctx, d.ID, "r"); err == nil {
		t.Fatal("DropGoal of a draft goal succeeded")
	}
	if _, err := s.DropGoal(ctx, "nope", "r"); err == nil {
		t.Fatal("DropGoal of a missing goal succeeded")
	}
}
