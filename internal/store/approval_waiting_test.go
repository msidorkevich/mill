package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// awrQueued creates a verified task id approved at attempt 1.
func awrQueued(t *testing.T, s *Store, id string) {
	t.Helper()
	verifiedTask(t, s, id)
	approve(t, s, id, 1)
}

// awrReason returns ApprovalWaitingReason of id, failing the test on an error.
func awrReason(t *testing.T, s *Store, id string) string {
	t.Helper()
	r, err := s.ApprovalWaitingReason(context.Background(), id)
	if err != nil {
		t.Fatalf("ApprovalWaitingReason(%s): %v", id, err)
	}
	return r
}

// awrRecord records reason for id and returns whether an event was appended.
func awrRecord(t *testing.T, s *Store, id, reason string) bool {
	t.Helper()
	added, err := s.RecordApprovalWaiting(context.Background(), id, 1, reason)
	if err != nil {
		t.Fatalf("RecordApprovalWaiting(%s, %q): %v", id, reason, err)
	}
	return added
}

func TestApprovalWaitingReasonRecordedAndClearedByPublish(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	awrQueued(t, s, "a")
	if got := awrReason(t, s, "a"); got != "" {
		t.Fatalf("reason before any record = %q, want empty", got)
	}
	if !awrRecord(t, s, "a", "publishes when p is published") {
		t.Fatal("first record appended no event")
	}
	if got := awrReason(t, s, "a"); got != "publishes when p is published" {
		t.Fatalf("reason = %q, want the recorded one", got)
	}
	evs := eventsOfKind(t, s, "a", "task-approval-waiting")
	if len(evs) != 1 || evs[0]["attempt"] != float64(1) || evs[0]["reason"] != "publishes when p is published" {
		t.Fatalf("task-approval-waiting events = %v", evs)
	}
	// A task-published event ends the reason even before the status changes.
	if _, err := s.AppendEvent(ctx, "task-published", "", "a", map[string]string{"sha": "abc"}); err != nil {
		t.Fatal(err)
	}
	if got := awrReason(t, s, "a"); got != "" {
		t.Errorf("reason after task-published = %q, want empty", got)
	}
	if err := s.SetTaskStatus(ctx, "a", TaskPublished, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := awrReason(t, s, "a"); got != "" {
		t.Errorf("reason of a published task = %q, want empty", got)
	}
}

func TestApprovalWaitingReasonClearedWhenTaskLeavesVerified(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	awrQueued(t, s, "a")
	awrRecord(t, s, "a", "publishes when p is published")
	// A restack block keeps the approval, but the task is no longer verified.
	if err := s.SetTaskStatus(ctx, "a", TaskBlocked, "", "restack conflicts"); err != nil {
		t.Fatal(err)
	}
	if tk, err := s.GetTask(ctx, "a"); err != nil || !tk.Approved {
		t.Fatalf("a = %+v, %v; want the approval kept", tk, err)
	}
	if got := awrReason(t, s, "a"); got != "" {
		t.Errorf("reason of a blocked task = %q, want empty", got)
	}
	// Back to verified: the status change ended the old reason, so it does not come back.
	if err := s.SetTaskStatus(ctx, "a", TaskVerified, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := awrReason(t, s, "a"); got != "" {
		t.Errorf("reason after the task is verified again = %q, want empty", got)
	}

	// A cleared approval ends the reason too.
	awrQueued(t, s, "b")
	awrRecord(t, s, "b", "publishes when p is published")
	if err := s.ClearApproval(ctx, "b", "review it again"); err != nil {
		t.Fatal(err)
	}
	if got := awrReason(t, s, "b"); got != "" {
		t.Errorf("reason after the approval is cleared = %q, want empty", got)
	}
}

func TestApprovalWaitingRecordSkipsUnchangedReason(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	awrQueued(t, s, "a")
	if !awrRecord(t, s, "a", "publishes when p is published") {
		t.Fatal("first record appended no event")
	}
	if awrRecord(t, s, "a", "publishes when p is published") {
		t.Error("recording the same reason again appended an event")
	}
	if n := len(eventsOfKind(t, s, "a", "task-approval-waiting")); n != 1 {
		t.Fatalf("task-approval-waiting events after the same reason twice = %d, want 1", n)
	}
	if !awrRecord(t, s, "a", "publishes when q is published") {
		t.Error("recording a changed reason appended no event")
	}
	if n := len(eventsOfKind(t, s, "a", "task-approval-waiting")); n != 2 {
		t.Fatalf("task-approval-waiting events after a changed reason = %d, want 2", n)
	}
	if got := awrReason(t, s, "a"); got != "publishes when q is published" {
		t.Errorf("reason = %q, want the changed one", got)
	}
}

func TestApprovalWaitingReasonsBatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	awrQueued(t, s, "a")
	awrRecord(t, s, "a", "waits for p")
	awrQueued(t, s, "b")
	awrRecord(t, s, "b", "waits for q")
	awrQueued(t, s, "c") // approved but nothing recorded
	awrQueued(t, s, "d")
	awrRecord(t, s, "d", "waits for r")
	if err := s.SetTaskStatus(ctx, "d", TaskBlocked, "", "restack conflicts"); err != nil {
		t.Fatal(err)
	}
	awrQueued(t, s, "e")
	awrRecord(t, s, "e", "waits for s")
	approve(t, s, "e", 1) // a new approval ends the old reason

	got, err := s.ApprovalWaitingReasons(ctx, []string{"a", "b", "c", "d", "e", "missing"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"a": "waits for p", "b": "waits for q"}
	if len(got) != len(want) {
		t.Fatalf("reasons = %v, want %v", got, want)
	}
	for id, r := range want {
		if got[id] != r {
			t.Errorf("reason of %s = %q, want %q", id, got[id], r)
		}
	}
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		if one := awrReason(t, s, id); one != got[id] {
			t.Errorf("ApprovalWaitingReason(%s) = %q, batch says %q", id, one, got[id])
		}
	}
	if got, err := s.ApprovalWaitingReasons(ctx, nil); err != nil || len(got) != 0 {
		t.Errorf("reasons of no ids = %v, %v; want empty", got, err)
	}
}

func TestApprovalWaitingReasonCorruptEventNamesSeq(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	awrQueued(t, s, "a")
	seq, err := s.AppendEvent(ctx, "task-approval-waiting", "", "a", []int{1})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.ApprovalWaitingReason(ctx, "a")
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("event %d ", seq)) {
		t.Errorf("err = %v, want one naming event %d", err, seq)
	}
}
