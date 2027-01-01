package store

import (
	"context"
	"testing"
)

// awrQueued creates a verified task id approved at attempt 1.
func awrQueued(t *testing.T, s *Store, id string) {
	t.Helper()
	verifiedTask(t, s, id)
	approve(t, s, id, 1)
}

// aptEvent appends an event of kind for id.
func aptEvent(t *testing.T, s *Store, kind, id string) {
	t.Helper()
	if _, err := s.AppendEvent(context.Background(), kind, "", id, map[string]string{}); err != nil {
		t.Fatal(err)
	}
}

// aptBranch records the branch of id at head, its gate passed at gate.
func aptBranch(t *testing.T, s *Store, id, head, gate string) {
	t.Helper()
	if err := s.SaveBranch(context.Background(), Branch{TaskID: id, Name: "mill/" + id, HeadSHA: head, GateSHA: gate}); err != nil {
		t.Fatal(err)
	}
}

func TestApprovalWaitDoesNotComeBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := sawQueued(t, sawParent("p"))
	// Back to verified: the status change ended the old wait.
	for _, status := range []string{TaskBlocked, TaskVerified} {
		if err := s.SetTaskStatus(ctx, "a", status, "", ""); err != nil {
			t.Fatal(err)
		}
		sawWant(t, s, "a", Wait{})
	}
	awrQueued(t, s, "b")
	sawRecord(t, s, "b", sawParent("p"))
	if err := s.ClearApproval(ctx, "b", "review it again"); err != nil {
		t.Fatal(err)
	}
	sawWant(t, s, "b", Wait{})
}

func TestApprovalWaitsOfManyTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		awrQueued(t, s, id)
		if id != "c" { // c is approved with nothing recorded
			sawRecord(t, s, id, sawParent("p-"+id))
		}
	}
	if err := s.SetTaskStatus(ctx, "d", TaskBlocked, "", "restack conflicts"); err != nil {
		t.Fatal(err)
	}
	approve(t, s, "e", 1) // a new approval ends the old wait

	got, err := s.ApprovalWaits(ctx, []string{"a", "b", "c", "d", "e", "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got["a"].Equal(sawParent("p-a")) || !got["b"].Equal(sawParent("p-b")) {
		t.Errorf("waits = %+v, want those of a and b", got)
	}
	if got, err := s.ApprovalWaits(ctx, nil); err != nil || len(got) != 0 {
		t.Errorf("waits of no ids = %v, %v; want empty", got, err)
	}
}

func TestApprovalWaitIsNotAnsweredByEarlierOrUnrelatedEvents(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	awrQueued(t, s, "a")
	aptBranch(t, s, "a", "h1", "h1")
	aptEvent(t, s, "task-published", "p") // before the refusal: the wait is in force
	w := sawParent("q", "p")
	sawRecord(t, s, "a", w)
	aptEvent(t, s, "task-published", "other")
	sawWant(t, s, "a", w)
	aptEvent(t, s, "task-published", "p")
	sawWant(t, s, "a", Wait{Kind: WaitPass})
}

func TestApprovalWaitOfRestackedTaskWithNothingRefused(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	awrQueued(t, s, "a")
	sawWant(t, s, "a", Wait{})
	aptEvent(t, s, "task-restacked", "a")
	sawWant(t, s, "a", Wait{Kind: WaitPass, Detail: WaitDetailRestacked})
}
