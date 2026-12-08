package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// statusEvMaxSeq returns the highest event sequence number so far.
func statusEvMaxSeq(t *testing.T, s *Store) int64 {
	t.Helper()
	var n int64
	if err := s.DB().QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM events`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// statusEvExpect checks that an event of kind for taskID was recorded after seq, naming
// goalID and carrying data.status equal to status.
func statusEvExpect(t *testing.T, s *Store, after int64, kind, goalID, taskID, status string) {
	t.Helper()
	var gotGoal, data string
	err := s.DB().QueryRow(`SELECT COALESCE(goal_id, ''), data FROM events
		WHERE seq > ? AND kind = ? AND task_id = ? ORDER BY seq DESC LIMIT 1`, after, kind, taskID).
		Scan(&gotGoal, &data)
	if err != nil {
		t.Fatalf("%s event for %s after seq %d: %v", kind, taskID, after, err)
	}
	if gotGoal != goalID {
		t.Errorf("%s event for %s: goal_id %q, want %q", kind, taskID, gotGoal, goalID)
	}
	var d map[string]any
	if err := json.Unmarshal([]byte(data), &d); err != nil {
		t.Fatalf("%s event data %s: %v", kind, data, err)
	}
	if d["status"] != status {
		t.Errorf("%s event for %s: data.status %v, want %q (data %s)", kind, taskID, d["status"], status, data)
	}
}

func TestEveryTaskStatusEventNamesItsGoal(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "mill.db"))
	ctx := context.Background()
	g := addTaskGoal(t, s, GoalApproved)
	a, b := TaskID(g, "a"), TaskID(g, "b")

	step := func(name string, op func() error, kind, task, status string) {
		t.Helper()
		before := statusEvMaxSeq(t, s)
		if err := op(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		statusEvExpect(t, s, before, kind, g, task, status)
	}
	set := func(id, status string) func() error {
		return func() error { return s.SetTaskStatus(ctx, id, status, "", "") }
	}

	step("set running", set(a, TaskRunning), "task-status", a, TaskRunning)
	step("recover", func() error {
		n, _, err := s.RecoverInterrupted(ctx, nil)
		if err == nil && n != 1 {
			t.Errorf("recovered %d tasks, want 1", n)
		}
		return err
	}, "task-recovered", a, TaskPending)
	step("set running again", set(a, TaskRunning), "task-status", a, TaskRunning)
	step("set verified", set(a, TaskVerified), "task-status", a, TaskVerified)
	step("block restack", func() error { return s.BlockRestack(ctx, a, TaskVerified, "conflict") },
		"task-status", a, TaskBlocked)
	step("restore verified", set(a, TaskVerified), "task-status", a, TaskVerified)
	step("request changes", func() error { return s.RequestChanges(ctx, a, 1, []string{"fix"}, "fix it") },
		"task-status", a, TaskPending)
	step("set running for reject", set(a, TaskRunning), "task-status", a, TaskRunning)
	step("verified for reject", set(a, TaskVerified), "task-status", a, TaskVerified)

	before := statusEvMaxSeq(t, s)
	held, err := s.RejectTask(ctx, a, "wrong")
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if len(held) != 1 || held[0] != b {
		t.Fatalf("reject held %v, want [%s]", held, b)
	}
	statusEvExpect(t, s, before, "task-status", g, a, TaskBlocked)
	statusEvExpect(t, s, before, "task-status", g, b, TaskBlocked)

	before = statusEvMaxSeq(t, s)
	if _, err := s.ResetGoalTasks(ctx, g, []string{TaskBlocked}, "", "retry"); err != nil {
		t.Fatalf("reset: %v", err)
	}
	statusEvExpect(t, s, before, "task-status", g, a, TaskPending)
	statusEvExpect(t, s, before, "task-status", g, b, TaskPending)

	step("drop", func() error { return s.DropTask(ctx, b, "not needed") }, "task-dropped", b, TaskDropped)
}

func TestCreationEventsCarryInitialStatus(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "mill.db"))
	ctx := context.Background()

	gl, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	var data string
	if err := s.DB().QueryRow(`SELECT data FROM events WHERE kind = 'goal-created' AND goal_id = ?`, gl.ID).Scan(&data); err != nil {
		t.Fatal(err)
	}
	var d map[string]string
	if err := json.Unmarshal([]byte(data), &d); err != nil {
		t.Fatal(err)
	}
	if d["status"] != GoalDraft || d["title"] != "goal" {
		t.Errorf("goal-created data %s, want title goal and status %s", data, GoalDraft)
	}

	p := plan.Plan{Goal: "goal", Assumptions: []string{}, Tasks: []taskspec.Spec{addTaskSpec("a")}}
	if err := s.ApproveGoal(ctx, gl.ID, p); err != nil {
		t.Fatal(err)
	}
	statusEvExpect(t, s, 0, "task-created", gl.ID, TaskID(gl.ID, "a"), TaskPending)

	if _, err := s.AddGoalTask(ctx, gl.ID, addTaskSpec("c"), "", plan.Toolchain{}); err != nil {
		t.Fatal(err)
	}
	statusEvExpect(t, s, 0, "task-created", gl.ID, TaskID(gl.ID, "c"), TaskPending)
	statusEvExpect(t, s, 0, "task-added", gl.ID, TaskID(gl.ID, "c"), TaskPending)

	if err := s.CreateTask(ctx, addTaskSpec("solo")); err != nil {
		t.Fatal(err)
	}
	statusEvExpect(t, s, 0, "task-created", "", "solo", TaskPending)
}
