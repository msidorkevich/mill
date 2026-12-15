package store

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

// statusEventTasks returns the task's events, failing the test on error.
func statusEventTasks(t *testing.T, s *Store, id string) []Event {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func TestSetTaskStatusWithEventWritesStatusAndEventTogether(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	goalID := addTaskGoal(t, s, GoalApproved)
	a := TaskID(goalID, "a")
	storeSeedStatus(t, s, a, TaskRunning)
	before := len(statusEventTasks(t, s, a))

	reason := "requeued: dependency x was reopened"
	if err := s.SetTaskStatusWithEvent(ctx, a, TaskPending, "", reason,
		"task-requeued", map[string]string{"dependency": "x"}); err != nil {
		t.Fatalf("SetTaskStatusWithEvent: %v", err)
	}

	task, err := s.GetTask(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != TaskPending || task.Reason != reason {
		t.Fatalf("task %s: status %q reason %q, want %q %q", a, task.Status, task.Reason, TaskPending, reason)
	}

	evs := statusEventTasks(t, s, a)[before:]
	if len(evs) != 2 {
		t.Fatalf("new events: got %d (%+v), want 2", len(evs), evs)
	}
	if evs[0].Kind != "task-status" || evs[1].Kind != "task-requeued" {
		t.Fatalf("new event kinds: %q, %q; want task-status, task-requeued", evs[0].Kind, evs[1].Kind)
	}
	for _, e := range evs {
		if e.GoalID != goalID || e.TaskID != a {
			t.Errorf("event %s: goal %q task %q, want %q %q", e.Kind, e.GoalID, e.TaskID, goalID, a)
		}
	}
	var status, extra map[string]string
	if err := json.Unmarshal(evs[0].Data, &status); err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"status": TaskPending, "phase": "", "reason": reason}; !reflect.DeepEqual(status, want) {
		t.Errorf("task-status data: %v, want %v", status, want)
	}
	if err := json.Unmarshal(evs[1].Data, &extra); err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"dependency": "x"}; !reflect.DeepEqual(extra, want) {
		t.Errorf("task-requeued data: %v, want %v", extra, want)
	}
}

func TestSetTaskStatusWithEventRefusedTransitionWritesNothing(t *testing.T) {
	t.Parallel()
	for _, from := range []string{TaskLanded, TaskDropped} {
		t.Run(from, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s := newStore(t)
			id := TaskID(addTaskGoal(t, s, GoalApproved), "b") // b has no dependents, so it can be dropped
			storeSeedStatus(t, s, id, from)
			before := statusEventTasks(t, s, id)

			err := s.SetTaskStatusWithEvent(ctx, id, TaskPending, "", "requeued",
				"task-requeued", map[string]string{"dependency": "x"})
			if err == nil {
				t.Fatalf("SetTaskStatusWithEvent from %s to pending: got nil error, want id refusal", from)
			}
			task, err := s.GetTask(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if task.Status != from {
				t.Errorf("task %s status: %q, want unchanged %q", id, task.Status, from)
			}
			if after := statusEventTasks(t, s, id); len(after) != len(before) {
				t.Errorf("task %s events: %d after refusal, want %d (new: %+v)", id, len(after), len(before), after[len(before):])
			}
		})
	}
}
