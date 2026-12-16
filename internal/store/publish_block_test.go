package store

import (
	"context"
	"testing"
)

// spbApproved creates a verified task approved at attempt 1.
func spbApproved(t *testing.T, s *Store, id string) {
	t.Helper()
	verifiedTask(t, s, id)
	approve(t, s, id, 1)
}

func spbTask(t *testing.T, s *Store, id string) Task {
	t.Helper()
	task, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestPublishBlockKeepsApprovalAndRecordsAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	spbApproved(t, s, "t")
	before := len(eventsOfKind(t, s, "t", "task-status"))
	for _, reason := range []string{"publish failed", "publish failed again"} {
		if err := s.BlockPublish(ctx, "t", 0, reason); err != nil {
			t.Fatal(err)
		}
		got := spbTask(t, s, "t")
		if got.Status != TaskBlocked || got.Reason != reason || !got.Approved ||
			got.ApprovedAttempt != 1 || got.PublishBlocked != 1 {
			t.Fatalf("task = %+v", got)
		}
	}
	evs := eventsOfKind(t, s, "t", "task-status")
	if len(evs) != before+2 || evs[len(evs)-1]["reason"] != "publish failed again" {
		t.Fatalf("task-status events = %v", evs)
	}
}

func TestPublishBlockTakesTaskJustBlockedByAFailedMove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	spbApproved(t, s, "t")
	if err := s.BlockRestack(ctx, "t", TaskVerified, "conflict"); err != nil {
		t.Fatal(err)
	}
	if err := s.BlockPublish(ctx, "t", 0, "no attempt"); err == nil {
		t.Fatal("blocked without the approved attempt")
	}
	if err := s.BlockPublish(ctx, "t", 1, "move failed"); err != nil {
		t.Fatal(err)
	}
	got := spbTask(t, s, "t")
	if got.PublishBlocked != 1 || got.Reason != "move failed" || got.RestackBlockedFrom != "" || !got.Approved {
		t.Fatalf("task = %+v", got)
	}
}

func TestPublishBlockRefusesUnapprovedTask(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	verifiedTask(t, s, "t")
	if err := s.BlockPublish(context.Background(), "t", 1, "publish failed"); err == nil {
		t.Fatal("blocked an unapproved task")
	}
	if got := spbTask(t, s, "t"); got.Status != TaskVerified || got.PublishBlocked != 0 {
		t.Fatalf("task = %+v", got)
	}
}

func TestRestorePublishBlockedApprovesLatestAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	spbApproved(t, s, "t")
	if err := s.BlockPublish(ctx, "t", 0, "publish failed"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartAttempt(ctx, "t", 3, "resolver"); err != nil {
		t.Fatal(err)
	}
	if err := s.RestorePublishBlocked(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	got := spbTask(t, s, "t")
	if got.Status != TaskVerified || !got.Approved || got.ApprovedAttempt != 3 ||
		got.Reason != "" || got.PublishBlocked != 0 {
		t.Fatalf("task = %+v", got)
	}
	evs := eventsOfKind(t, s, "t", "task-status")
	if evs[len(evs)-1]["status"] != TaskVerified {
		t.Fatalf("last task-status event = %v", evs[len(evs)-1])
	}
}

func TestRestorePublishBlockedRefusesOtherTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	spbApproved(t, s, "verified")
	spbApproved(t, s, "restack")
	if err := s.BlockRestack(ctx, "restack", TaskVerified, "conflict"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"verified", "restack"} {
		before := spbTask(t, s, id)
		events := len(eventsOfKind(t, s, id, "task-status"))
		if err := s.RestorePublishBlocked(ctx, id); err == nil {
			t.Fatalf("restored %s", id)
		}
		after := spbTask(t, s, id)
		if after.Status != before.Status || after.Reason != before.Reason ||
			after.ApprovedAttempt != before.ApprovedAttempt || after.RestackBlockedFrom != before.RestackBlockedFrom ||
			len(eventsOfKind(t, s, id, "task-status")) != events {
			t.Fatalf("%s changed: %+v, was %+v", id, after, before)
		}
	}
}

func TestPublishBlockMarkClearedByOtherStatusChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, status := range []string{TaskPending, TaskRunning, TaskVerified, TaskBlocked, TaskDropped} {
		s := newStore(t)
		spbApproved(t, s, "t")
		if err := s.BlockPublish(ctx, "t", 0, "publish failed"); err != nil {
			t.Fatal(err)
		}
		if err := s.SetTaskStatus(ctx, "t", status, "", "other"); err != nil {
			t.Fatal(err)
		}
		if got := spbTask(t, s, "t"); got.PublishBlocked != 0 {
			t.Errorf("%s: publish_blocked = %d, want 0", status, got.PublishBlocked)
		}
	}
}
