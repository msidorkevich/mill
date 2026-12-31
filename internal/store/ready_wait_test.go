package store

import (
	"context"
	"errors"
	"testing"
)

func rwSet(t *testing.T, s *Store, id, reason string) {
	t.Helper()
	if err := s.SetReadyWait(context.Background(), id, reason); err != nil {
		t.Fatalf("SetReadyWait(%s, %q): %v", id, reason, err)
	}
}

// rwSummary returns the wait reason TaskSummaries lists for id, failing when it lists no id.
func rwSummary(t *testing.T, s *Store, id string) string {
	t.Helper()
	sums, err := s.TaskSummaries(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, sum := range sums {
		if sum.ID == id {
			return sum.WaitReason
		}
	}
	t.Fatalf("TaskSummaries lists no %s: %+v", id, sums)
	return ""
}

func TestSetReadyWaitSetsAndClearsOnPublishedStatuses(t *testing.T) {
	t.Parallel()
	spsEach(t, func(t *testing.T, status string) {
		ctx := context.Background()
		s := repoScopeSetup(t, nil).a
		storeSeedStatus(t, s, "a-pending", status)
		events := swrEvents(t, s)
		before := swrTask(t, s, "a-pending")

		rwSet(t, s, "a-pending", "waiting for b to land")
		got := swrTask(t, s, "a-pending")
		if got.Status != status || got.WaitReason != "waiting for b to land" {
			t.Fatalf("task = %s, wait reason %q; want %s with the reason", got.Status, got.WaitReason, status)
		}
		if !got.UpdatedAt.Equal(before.UpdatedAt) {
			t.Errorf("updated_at = %v, want %v left alone", got.UpdatedAt, before.UpdatedAt)
		}
		if r := rwSummary(t, s, "a-pending"); r != "waiting for b to land" {
			t.Errorf("summary wait reason = %q", r)
		}

		// The same value again writes nothing.
		tok, err := s.ChangeToken(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rwSet(t, s, "a-pending", "waiting for b to land")
		if after, err := s.ChangeToken(ctx); err != nil || after != tok {
			t.Errorf("an unchanged reason wrote to the store (%d, was %d, %v)", after, tok, err)
		}

		rwSet(t, s, "a-pending", "")
		if got := swrTask(t, s, "a-pending"); got.WaitReason != "" {
			t.Errorf("wait reason = %q after clearing it", got.WaitReason)
		}
		if r := rwSummary(t, s, "a-pending"); r != "" {
			t.Errorf("summary wait reason = %q after clearing it", r)
		}
		if n := swrEvents(t, s); n != events {
			t.Errorf("%d events, want %d: a ready wait records none", n, events)
		}
	})
}

func TestSetReadyWaitLeavesOtherStatusesUnchanged(t *testing.T) {
	t.Parallel()
	for _, status := range []string{TaskPending, TaskRunning, TaskVerified, TaskBlocked, TaskLanded} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			s := repoScopeSetup(t, nil).a
			storeSeedStatus(t, s, "a-pending", status)
			before := swrTask(t, s, "a-pending")
			rwSet(t, s, "a-pending", "waiting: x")
			got := swrTask(t, s, "a-pending")
			if got.Status != status || got.WaitReason != before.WaitReason || !got.UpdatedAt.Equal(before.UpdatedAt) {
				t.Errorf("task = %s, wait reason %q, updated %v; want %s, %q, %v unchanged",
					got.Status, got.WaitReason, got.UpdatedAt, status, before.WaitReason, before.UpdatedAt)
			}
		})
	}
}

func TestSetReadyWaitRefusesUnknownTaskAndOtherRepository(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	if err := st.a.SetReadyWait(ctx, "none", "waiting: x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown task: %v, want ErrNotFound", err)
	}
	storeSeedStatus(t, st.b, "b-pending", TaskPublished)
	var other *OtherRepoError
	if err := st.a.SetReadyWait(ctx, "b-pending", "waiting: x"); !errors.As(err, &other) {
		t.Errorf("task of another repository: %v, want *OtherRepoError", err)
	}
	if got := swrTask(t, st.b, "b-pending"); got.WaitReason != "" {
		t.Errorf("task of another repository got wait reason %q", got.WaitReason)
	}
}

func TestSetReadyWaitClearedByAStatusChange(t *testing.T) {
	t.Parallel()
	for _, step := range []struct{ from, to string }{
		{TaskPublished, TaskLanded},
		{TaskPublished, TaskCIGreen},
		{TaskCIGreen, TaskCIRed},
		{TaskCIRed, TaskLanded},
	} {
		t.Run(step.from+"-"+step.to, func(t *testing.T) {
			t.Parallel()
			s := repoScopeSetup(t, nil).a
			storeSeedStatus(t, s, "a-pending", step.from)
			rwSet(t, s, "a-pending", "waiting: x")
			if err := s.SetTaskStatus(context.Background(), "a-pending", step.to, "", ""); err != nil {
				t.Fatal(err)
			}
			if got := swrTask(t, s, "a-pending"); got.Status != step.to || got.WaitReason != "" {
				t.Errorf("status %s, wait reason %q; want %s with the reason cleared", got.Status, got.WaitReason, step.to)
			}
		})
	}
}
