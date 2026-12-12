package store

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

// landAnyStatuses returns the statuses of the task-status events of task id, in order.
func landAnyStatuses(t *testing.T, s *Store, id string) []string {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		if e.Kind != "task-status" {
			continue
		}
		var d map[string]string
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d["status"])
	}
	return out
}

func TestLandAnyStatusLandMergedTakesFailedAndPendingStraightToLanded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, from := range []string{TaskFailed, TaskPending} {
		t.Run(from, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			transitionTestTask(t, s, "t1", from)
			before := landAnyStatuses(t, s, "t1")
			if err := s.LandMerged(ctx, "t1", "its published commit reached origin/main"); err != nil {
				t.Fatal(err)
			}
			tk, err := s.GetTask(ctx, "t1")
			if err != nil {
				t.Fatal(err)
			}
			if tk.Status != TaskLanded {
				t.Fatalf("status = %s, want landed", tk.Status)
			}
			if got := landAnyStatuses(t, s, "t1")[len(before):]; !reflect.DeepEqual(got, []string{TaskLanded}) {
				t.Fatalf("status events of the landing = %v, want [landed]", got)
			}
		})
	}
}

func TestLandAnyStatusTransitionTableAllowsLandingFromFailedPendingAndRunning(t *testing.T) {
	t.Parallel()
	for _, from := range []string{TaskFailed, TaskPending, TaskRunning} {
		if !LegalTaskTransition(from, TaskLanded) {
			t.Errorf("%s -> landed refused, want it allowed", from)
		}
		if path, err := TaskStatusPath(from, TaskLanded); err != nil || !reflect.DeepEqual(path, []string{TaskLanded}) {
			t.Errorf("TaskStatusPath(%s, landed) = %v, %v; want [landed]", from, path, err)
		}
	}
	for _, from := range []string{TaskLanded, TaskDropped} {
		if NextTaskStatuses(from) != nil {
			t.Errorf("%s has transitions %v, want none", from, NextTaskStatuses(from))
		}
	}
}
