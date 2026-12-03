package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func taskStatus(t *testing.T, s *Store, id string) (status, reason string) {
	t.Helper()
	tk, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk.Status, tk.Reason
}

func lastEvent(t *testing.T, s *Store) Event {
	t.Helper()
	evs, err := s.Events(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) == 0 {
		t.Fatal("no events")
	}
	return evs[len(evs)-1]
}

func TestDroppedIsAValidFinishedStatus(t *testing.T) {
	t.Parallel()
	if !slices.Contains(TaskStatuses, TaskDropped) {
		t.Fatalf("TaskStatuses %v lacks %q", TaskStatuses, TaskDropped)
	}
	for _, st := range TaskStatuses {
		want := st == TaskLanded || st == TaskDropped
		if Finished(st) != want {
			t.Errorf("Finished(%q) = %v, want %v", st, !want, want)
		}
	}
	if Done(TaskDropped) {
		t.Error("Done(dropped) = true, want false: later tasks cannot build on dropped work")
	}
}

func TestDropBlockedTaskSetsDroppedAndRecordsEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := depsGoal(t, s)
	d := TaskID(g, "d")
	if _, err := s.StartAttempt(ctx, d, 1, RoleImplementer); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, d, TaskBlocked, "", "stuck"); err != nil {
		t.Fatal(err)
	}
	if err := s.DropTask(ctx, d, "no longer needed"); err != nil {
		t.Fatalf("DropTask: %v", err)
	}
	if st, r := taskStatus(t, s, d); st != TaskDropped || r != "no longer needed" {
		t.Fatalf("task = %s %q, want dropped %q", st, r, "no longer needed")
	}
	e := lastEvent(t, s)
	if e.Kind != "task-dropped" || e.TaskID != d || e.GoalID != g {
		t.Fatalf("last event = %s %s/%s, want task-dropped for %s", e.Kind, e.GoalID, e.TaskID, d)
	}
	var data map[string]string
	if err := json.Unmarshal(e.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data["reason"] != "no longer needed" || data["status"] != TaskDropped || data["from"] != TaskBlocked {
		t.Fatalf("event data = %v", data)
	}
}

func TestDropNeverRunPendingTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := depsGoal(t, s)
	d := TaskID(g, "d")
	if err := s.DropTask(ctx, d, "out of scope"); err != nil {
		t.Fatalf("DropTask: %v", err)
	}
	if st, _ := taskStatus(t, s, d); st != TaskDropped {
		t.Fatalf("status = %s, want dropped", st)
	}
	if e := lastEvent(t, s); e.Kind != "task-dropped" || !strings.Contains(string(e.Data), "out of scope") {
		t.Fatalf("last event = %s %s, want task-dropped with the reason", e.Kind, e.Data)
	}
}

func TestDropRefusesOtherStatusesWithActionableErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		status, want string
		attempt      bool
	}{
		{TaskPending, "attempt", true},
		{TaskRunning, "stop it first", false},
		{TaskVerified, "request changes", false},
		{TaskPublished, "merge it", false},
		{TaskLanded, "nothing to drop", false},
		{TaskFailed, "failed", false},
		{TaskDropped, "already dropped", false},
	}
	for _, c := range cases {
		t.Run(c.status, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s := newStore(t)
			g := depsGoal(t, s)
			d := TaskID(g, "d")
			if c.attempt {
				if _, err := s.StartAttempt(ctx, d, 1, RoleImplementer); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.SetTaskStatus(ctx, d, c.status, "", "was "+c.status); err != nil {
				t.Fatal(err)
			}
			before := lastEvent(t, s).Seq
			err := s.DropTask(ctx, d, "drop")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("DropTask of %s task: err = %v, want one containing %q", c.status, err, c.want)
			}
			if st, r := taskStatus(t, s, d); st != c.status || r != "was "+c.status {
				t.Fatalf("task changed to %s %q after a refused drop", st, r)
			}
			if after := lastEvent(t, s).Seq; after != before {
				t.Fatalf("refused drop recorded an event (seq %d -> %d)", before, after)
			}
		})
	}
}

func TestDropRefusesUnfinishedDependentsNamingThem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := depsGoal(t, s) // b <- a, c <- b, a
	a, b, c := TaskID(g, "a"), TaskID(g, "b"), TaskID(g, "c")
	if err := s.SetTaskStatus(ctx, a, TaskBlocked, "", "stuck"); err != nil {
		t.Fatal(err)
	}
	err := s.DropTask(ctx, a, "drop")
	if err == nil || !strings.Contains(err.Error(), b) || !strings.Contains(err.Error(), c) {
		t.Fatalf("err = %v, want one naming %s and %s", err, b, c)
	}
	if st, _ := taskStatus(t, s, a); st != TaskBlocked {
		t.Fatalf("status = %s after a refused drop, want blocked", st)
	}

	// Once every dependent is landed or dropped, the drop goes through.
	if err := s.DropTask(ctx, c, "drop c"); err != nil {
		t.Fatalf("drop c: %v", err)
	}
	err = s.DropTask(ctx, a, "drop")
	if err == nil || !strings.Contains(err.Error(), b) || strings.Contains(err.Error(), c) {
		t.Fatalf("err = %v, want one naming only %s", err, b)
	}
	if err := s.SetTaskStatus(ctx, b, TaskLanded, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.DropTask(ctx, a, "drop"); err != nil {
		t.Fatalf("drop a with landed and dropped dependents: %v", err)
	}
	if st, _ := taskStatus(t, s, a); st != TaskDropped {
		t.Fatalf("status = %s, want dropped", st)
	}
}

func TestDropUnknownTaskIsNotFound(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	if err := s.DropTask(context.Background(), "nope", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestDeleteDraftGoalRemovesItAndRecordsEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	keep, err := s.CreateGoal(ctx, "keep", nil)
	if err != nil {
		t.Fatal(err)
	}
	g, err := s.CreateGoal(ctx, "draft", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteDraftGoal(ctx, g.ID); err != nil {
		t.Fatalf("DeleteDraftGoal: %v", err)
	}
	if _, err := s.GetGoal(ctx, g.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetGoal after delete: err = %v, want ErrNotFound", err)
	}
	if _, err := s.GetGoal(ctx, keep.ID); err != nil {
		t.Fatalf("other goal was touched: %v", err)
	}
	if e := lastEvent(t, s); e.Kind != "goal-deleted" || e.GoalID != g.ID {
		t.Fatalf("last event = %s %s, want goal-deleted %s", e.Kind, e.GoalID, g.ID)
	}
	// The deleted goal's id is not handed out again.
	next, err := s.CreateGoal(ctx, "next", nil)
	if err != nil {
		t.Fatal(err)
	}
	if next.ID == g.ID {
		t.Fatalf("new goal reused deleted id %s", g.ID)
	}
}

func TestDeleteDraftGoalRefusesNonDraftGoal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := depsGoal(t, s)
	err := s.DeleteDraftGoal(ctx, g)
	if err == nil || !strings.Contains(err.Error(), GoalApproved) {
		t.Fatalf("err = %v, want a refusal naming status %s", err, GoalApproved)
	}
	if _, err := s.GetGoal(ctx, g); err != nil {
		t.Fatalf("goal gone after refused delete: %v", err)
	}
	tasks, err := s.GoalTasks(ctx, g)
	if err != nil || len(tasks) != 4 {
		t.Fatalf("tasks = %d, %v; want 4 untouched", len(tasks), err)
	}
	if err := s.DeleteDraftGoal(ctx, "g99"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete unknown goal: err = %v, want ErrNotFound", err)
	}
}
