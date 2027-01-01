package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// sawParent is the wait of a task for the publish of tasks.
func sawParent(tasks ...string) Wait {
	return Wait{Kind: WaitParent, For: WaitForPublish, Tasks: tasks}
}

// sawRecord records w for id and returns whether an event was appended.
func sawRecord(t *testing.T, s *Store, id string, w Wait) bool {
	t.Helper()
	added, err := s.RecordApprovalWait(context.Background(), id, 1, w)
	if err != nil {
		t.Fatalf("RecordApprovalWait(%s, %+v): %v", id, w, err)
	}
	return added
}

// sawWant checks what ApprovalWaits returns for id; the zero wait means nothing.
func sawWant(t *testing.T, s *Store, id string, want Wait) {
	t.Helper()
	m, err := s.ApprovalWaits(context.Background(), []string{id, "missing"})
	if err != nil {
		t.Fatalf("ApprovalWaits(%s): %v", id, err)
	}
	got, ok := m[id]
	if ok == want.IsZero() || !got.Equal(want) || len(m) > 1 {
		t.Errorf("ApprovalWaits(%s) = %+v, want %+v", id, m, want)
	}
}

// sawQueued returns a store with the approved task a, waiting on w.
func sawQueued(t *testing.T, w Wait) *Store {
	t.Helper()
	s := newStore(t)
	awrQueued(t, s, "a")
	aptBranch(t, s, "a", "h1", "h1")
	sawRecord(t, s, "a", w)
	return s
}

func TestApprovalWaitRecordedOnceWithItsTextAndTasks(t *testing.T) {
	t.Parallel()
	w := sawParent("p", "q")
	s := sawQueued(t, w)
	sawWant(t, s, "a", w)
	if sawRecord(t, s, "a", sawParent("p", "q")) {
		t.Error("an equal wait was recorded again")
	}
	evs := eventsOfKind(t, s, "a", "task-approval-waiting")
	if len(evs) != 1 {
		t.Fatalf("events = %v, want one", evs)
	}
	if evs[0]["reason"] != w.Text() || fmt.Sprint(evs[0]["waits_for"]) != "[p q]" || evs[0]["wait"] == nil {
		t.Errorf("event = %v, want the wait, its text and its tasks", evs[0])
	}
	if !sawRecord(t, s, "a", sawParent("p")) {
		t.Error("a changed wait was not recorded")
	}
	sawWant(t, s, "a", sawParent("p"))
}

func TestApprovalWaitKeptAfterNamedTaskLands(t *testing.T) {
	t.Parallel()
	w := sawParent("p", "q")
	s := sawQueued(t, w)
	aptEvent(t, s, "task-published", "p")
	aptEvent(t, s, "task-landed", "p")
	sawWant(t, s, "a", w)
	aptEvent(t, s, "task-published", "q")
	sawWant(t, s, "a", w)
	if sawRecord(t, s, "a", w) {
		t.Error("the wait still in force was recorded again")
	}
}

func TestApprovalWaitBecomesPassWhenAnswered(t *testing.T) {
	t.Parallel()
	gated := Wait{Kind: WaitPass}
	ungated := Wait{Kind: WaitPass, Detail: WaitDetailRestacked}
	if got := gated.Text(); got != waitingForPass {
		t.Errorf("text once gated = %q, want %q", got, waitingForPass)
	}
	if got := ungated.Text(); got != waitingForGate {
		t.Errorf("text until gated = %q, want %q", got, waitingForGate)
	}
	for _, tc := range []struct{ kind, of string }{
		{"task-published", "p"}, {"task-restacked", "a"}, {"task-gate", "a"},
	} {
		w := sawParent("p")
		s := sawQueued(t, w)
		aptEvent(t, s, tc.kind, tc.of)
		sawWant(t, s, "a", gated)
		aptBranch(t, s, "a", "h2", "h1")
		sawWant(t, s, "a", ungated)
		// The answered wait is no longer in force: refused again, it is recorded again.
		if !sawRecord(t, s, "a", w) {
			t.Errorf("after %s the wait refused again was not recorded", tc.kind)
		}
		sawWant(t, s, "a", w)
	}
}

func TestApprovalWaitEndsWithTheTasksOwnEvents(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"task-published", "task-landed", "task-status", "task-approval-cleared", "task-approved"} {
		s := sawQueued(t, sawParent("p"))
		aptEvent(t, s, kind, "a")
		sawWant(t, s, "a", Wait{})
	}
	s := sawQueued(t, sawParent("p"))
	if err := s.SetTaskStatus(context.Background(), "a", TaskBlocked, "", "restack conflicts"); err != nil {
		t.Fatal(err)
	}
	sawWant(t, s, "a", Wait{})
}

func TestApprovalWaitReadsEventsWithoutWait(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		waitsFor []string
		want     Wait
	}{
		{[]string{"p"}, sawParent("p")},
		{nil, Wait{Kind: WaitPass}},
	} {
		s := newStore(t)
		awrQueued(t, s, "a")
		if _, err := s.AppendEvent(context.Background(), "task-approval-waiting", "", "a",
			map[string]any{"attempt": 1, "reason": "any text", "waits_for": tc.waitsFor}); err != nil {
			t.Fatal(err)
		}
		sawWant(t, s, "a", tc.want)
	}
}

func TestApprovalWaitCorruptEventNamesSeq(t *testing.T) {
	t.Parallel()
	for _, data := range []any{[]int{1}, map[string]any{"wait": map[string]any{}}} {
		s := newStore(t)
		awrQueued(t, s, "a")
		seq, err := s.AppendEvent(context.Background(), "task-approval-waiting", "", "a", data)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.ApprovalWaits(context.Background(), []string{"a"})
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("event %d ", seq)) {
			t.Errorf("err = %v, want one naming event %d", err, seq)
		}
	}
}
