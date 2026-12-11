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

// aptEvent appends an event of kind for id.
func aptEvent(t *testing.T, s *Store, kind, id string) {
	t.Helper()
	if _, err := s.AppendEvent(context.Background(), kind, "", id, map[string]string{}); err != nil {
		t.Fatal(err)
	}
}

// aptWant checks the waiting reason of id through the single and the batch read.
func aptWant(t *testing.T, s *Store, id, want string) {
	t.Helper()
	if got := awrReason(t, s, id); got != want {
		t.Errorf("ApprovalWaitingReason(%s) = %q, want %q", id, got, want)
	}
	m, err := s.ApprovalWaitingReasons(context.Background(), []string{id})
	if err != nil {
		t.Fatal(err)
	}
	if m[id] != want {
		t.Errorf("ApprovalWaitingReasons[%s] = %q, want %q", id, m[id], want)
	}
}

// aptBranch records the branch of id at head, its gate passed at gate.
func aptBranch(t *testing.T, s *Store, id, head, gate string) {
	t.Helper()
	if err := s.SaveBranch(context.Background(), Branch{TaskID: id, Name: "mill/" + id, HeadSHA: head, GateSHA: gate}); err != nil {
		t.Fatal(err)
	}
}

func TestApprovalWaitingReasonEndsWhenNamedTaskPublishesOrLands(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"task-published", "task-landed"} {
		s := newStore(t)
		awrQueued(t, s, "a")
		aptBranch(t, s, "a", "h1", "h1")
		const reason = "publishes when p is published"
		aptEvent(t, s, kind, "p") // before the refusal: the reason is in force
		if _, err := s.RecordApprovalWaiting(context.Background(), "a", 1, reason, "q", "p"); err != nil {
			t.Fatal(err)
		}
		aptEvent(t, s, kind, "other")
		aptWant(t, s, "a", reason)
		aptEvent(t, s, kind, "p")
		aptWant(t, s, "a", waitingForPass)
		// Refused again: the same reason is recorded again, once, and is the one shown.
		if !awrRecord(t, s, "a", reason) || awrRecord(t, s, "a", reason) {
			t.Error("the reason refused again was not recorded exactly once")
		}
		aptWant(t, s, "a", reason)
	}
}

func TestApprovalWaitingReasonOfRestackedTaskFollowsItsGate(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	awrQueued(t, s, "a")
	aptBranch(t, s, "a", "h1", "h1")
	aptWant(t, s, "a", "") // approved, nothing refused
	awrRecord(t, s, "a", "publishes when `mill sync` moves it onto master")
	aptBranch(t, s, "a", "h2", "h1")
	aptEvent(t, s, "task-restacked", "a")
	aptWant(t, s, "a", waitingForGate)
	aptEvent(t, s, "task-gate", "a")
	aptWant(t, s, "a", waitingForGate) // red, or not recorded yet
	aptBranch(t, s, "a", "h2", "h2")
	aptWant(t, s, "a", waitingForPass)
	for _, r := range []string{waitingForGate, waitingForPass} {
		if !strings.HasPrefix(r, "publishes") {
			t.Errorf("derived reason %q does not start with publishes", r)
		}
	}
	awrRecord(t, s, "a", "publishes when p is published")
	aptWant(t, s, "a", "publishes when p is published")

	// Restacked after the approval with nothing refused at all.
	awrQueued(t, s, "b")
	aptEvent(t, s, "task-restacked", "b")
	aptWant(t, s, "b", waitingForGate)
}

func TestApprovalWaitingReasonOfOldEventStillReads(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	awrQueued(t, s, "a")
	if _, err := s.AppendEvent(context.Background(), "task-approval-waiting", "", "a",
		map[string]any{"attempt": 1, "reason": "publishes when p is published"}); err != nil {
		t.Fatal(err)
	}
	aptEvent(t, s, "task-published", "p")
	aptWant(t, s, "a", "publishes when p is published")
	if awrRecord(t, s, "a", "publishes when p is published") {
		t.Error("an unchanged reason was recorded again")
	}
}
