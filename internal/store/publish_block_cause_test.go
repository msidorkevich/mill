package store

import (
	"context"
	"testing"
)

// blockCauseBlocked creates a verified task approved at attempt 1 and blocks its publish
// with cause.
func blockCauseBlocked(t *testing.T, s *Store, id, cause string) {
	t.Helper()
	verifiedTask(t, s, id)
	approve(t, s, id, 1)
	if err := s.BlockPublishCause(context.Background(), id, 0, "publish refused", cause); err != nil {
		t.Fatal(err)
	}
}

func blockCauseTask(t *testing.T, s *Store, id string) Task {
	t.Helper()
	task, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestBlockCauseStoredAndReturnedByGetTask(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	blockCauseBlocked(t, s, "t", PublishBlockBaseMoved)
	got := blockCauseTask(t, s, "t")
	if got.Status != TaskBlocked || got.PublishBlocked != 1 || got.Reason != "publish refused" ||
		got.PublishBlockCause != PublishBlockBaseMoved {
		t.Fatalf("task = %+v", got)
	}
}

func TestBlockCauseEmptyForBlockPublish(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	verifiedTask(t, s, "t")
	approve(t, s, "t", 1)
	if err := s.BlockPublish(ctx, "t", 0, "publish failed"); err != nil {
		t.Fatal(err)
	}
	if got := blockCauseTask(t, s, "t"); got.PublishBlocked != 1 || got.PublishBlockCause != "" {
		t.Fatalf("task = %+v", got)
	}
}

func TestBlockCauseReplacedWhenReblocked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	blockCauseBlocked(t, s, "t", PublishBlockBaseMoved)
	if err := s.BlockPublishCause(ctx, "t", 0, "again", "other-cause"); err != nil {
		t.Fatal(err)
	}
	if got := blockCauseTask(t, s, "t"); got.PublishBlockCause != "other-cause" || got.Reason != "again" {
		t.Fatalf("task = %+v", got)
	}
	if err := s.BlockPublish(ctx, "t", 0, "plain"); err != nil {
		t.Fatal(err)
	}
	if got := blockCauseTask(t, s, "t"); got.PublishBlockCause != "" || got.PublishBlocked != 1 {
		t.Fatalf("task = %+v", got)
	}
}

func TestBlockCauseRefusedTaskUnchanged(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	verifiedTask(t, s, "t")
	if err := s.BlockPublishCause(context.Background(), "t", 1, "refused", PublishBlockBaseMoved); err == nil {
		t.Fatal("blocked an unapproved task")
	}
	if got := blockCauseTask(t, s, "t"); got.Status != TaskVerified || got.PublishBlockCause != "" {
		t.Fatalf("task = %+v", got)
	}
}

func TestBlockCauseClearedByRestorePublishBlocked(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	blockCauseBlocked(t, s, "t", PublishBlockBaseMoved)
	if err := s.RestorePublishBlocked(context.Background(), "t"); err != nil {
		t.Fatal(err)
	}
	if got := blockCauseTask(t, s, "t"); got.Status != TaskVerified || got.PublishBlocked != 0 || got.PublishBlockCause != "" {
		t.Fatalf("task = %+v", got)
	}
}

func TestBlockCauseClearedByOtherStatusChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, status := range []string{TaskPending, TaskRunning, TaskVerified, TaskBlocked, TaskDropped} {
		s := newStore(t)
		blockCauseBlocked(t, s, "t", PublishBlockBaseMoved)
		if err := s.SetTaskStatus(ctx, "t", status, "", "other"); err != nil {
			t.Fatal(err)
		}
		if got := blockCauseTask(t, s, "t"); got.PublishBlocked != 0 || got.PublishBlockCause != "" {
			t.Errorf("%s: task = %+v", status, got)
		}
	}
}
