package store

import (
	"context"
	"reflect"
	"testing"
)

// sbeHead is the published head of the tasks sbeTask creates.
const sbeHead = "sha-published"

// sbeTask returns a store with the approved, published task "a" in status.
func sbeTask(t *testing.T, status string) *Store {
	t.Helper()
	s := newStore(t)
	fixerReturnApproved(t, s, "a", status, sbeHead)
	return s
}

// sbeSendBack sends task "a" back with a ci-fix-started event carrying data.
func sbeSendBack(s *Store, data any) error {
	return s.RequestChangesWithEvent(context.Background(), "a", 1, []string{"fix CI"}, "CI failed", "ci-fix-started", data)
}

func TestRequestChangesWithEventSendsBackAndRecordsBothEvents(t *testing.T) {
	t.Parallel()
	for _, from := range []string{TaskPublished, TaskCIGreen, TaskCIRed, TaskMergeable} {
		t.Run(from, func(t *testing.T) {
			t.Parallel()
			s := sbeTask(t, from)
			before := len(statusEventTasks(t, s, "a"))
			if err := sbeSendBack(s, map[string]string{"sha": sbeHead}); err != nil {
				t.Fatal(err)
			}
			got := fixerReturnGet(t, s, "a")
			if got.Status != TaskPending || !got.SentBack || got.Reason != "CI failed" {
				t.Errorf("task = status %s, reason %q, sent back %v; want pending, \"CI failed\", sent back",
					got.Status, got.Reason, got.SentBack)
			}
			assertCleared(t, s, "a")
			var kinds []string
			for _, e := range statusEventTasks(t, s, "a")[before:] {
				kinds = append(kinds, e.Kind)
			}
			want := []string{"attempt-findings", "task-status", "task-approval-cleared", "ci-fix-started"}
			if !reflect.DeepEqual(kinds, want) {
				t.Errorf("new events = %v, want %v", kinds, want)
			}
			for kind, data := range map[string]map[string]any{
				"attempt-findings": {"attempt": float64(1), "findings": []any{"fix CI"}},
				"ci-fix-started":   {"sha": sbeHead},
			} {
				if evs := eventsOfKind(t, s, "a", kind); len(evs) != 1 || !reflect.DeepEqual(evs[0], data) {
					t.Errorf("%s events = %v, want one %v", kind, evs, data)
				}
			}
		})
	}
}

func TestRequestChangesWithEventChangesNothingWhenAStepFails(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, from string
		data       any
	}{
		{"illegal transition", TaskLanded, map[string]string{"sha": sbeHead}},
		// The extra event is the last step, so everything before it has to be rolled back.
		{"extra event cannot be written", TaskCIRed, make(chan int)},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := sbeTask(t, c.from)
			task, events := fixerReturnGet(t, s, "a"), statusEventTasks(t, s, "a")
			if err := sbeSendBack(s, c.data); err == nil {
				t.Fatal("RequestChangesWithEvent succeeded, want an error")
			}
			if got := fixerReturnGet(t, s, "a"); !reflect.DeepEqual(got, task) {
				t.Errorf("task changed:\n got %+v\nwant %+v", got, task)
			}
			if got := statusEventTasks(t, s, "a"); !reflect.DeepEqual(got, events) {
				t.Errorf("events changed:\n got %+v\nwant %+v", got, events)
			}
		})
	}
}
