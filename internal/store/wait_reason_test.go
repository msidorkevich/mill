package store

import (
	"context"
	"errors"
	"testing"
)

func swrTask(t *testing.T, s *Store, id string) Task {
	t.Helper()
	task, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func swrSet(t *testing.T, s *Store, id, reason string) {
	t.Helper()
	if err := s.SetWaitReason(context.Background(), id, reason); err != nil {
		t.Fatal(err)
	}
}

func swrEvents(t *testing.T, s *Store) (n int) {
	t.Helper()
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM events`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestWaitReasonIsStoredWithoutAnEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := repoScopeSetup(t, nil).a
	events := swrEvents(t, s)
	swrSet(t, s, "a-pending", "waiting: x")
	if got := swrTask(t, s, "a-pending"); got.WaitReason != "waiting: x" || got.Status != TaskPending {
		t.Fatalf("task = %+v", got)
	}
	sums, err := s.TaskSummaries(ctx, TaskPending)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, sum := range sums {
		if sum.ID == "a-pending" {
			found = sum.WaitReason == "waiting: x"
		} else if sum.WaitReason != "" {
			t.Errorf("summary of %s has wait reason %q", sum.ID, sum.WaitReason)
		}
	}
	if !found {
		t.Errorf("summaries = %+v, want the wait reason of a-pending", sums)
	}
	// The same value again writes nothing.
	before, err := s.ChangeToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	swrSet(t, s, "a-pending", "waiting: x")
	if after, err := s.ChangeToken(ctx); err != nil || after != before {
		t.Errorf("an unchanged reason wrote to the store (%d, was %d, %v)", after, before, err)
	}
	swrSet(t, s, "a-pending", "")
	if got := swrTask(t, s, "a-pending"); got.WaitReason != "" {
		t.Errorf("wait reason = %q after clearing it", got.WaitReason)
	}
	if n := swrEvents(t, s); n != events {
		t.Errorf("%d events, want %d: a wait reason records none", n, events)
	}
}

func TestWaitReasonTouchesOnlyPendingTasksOfTheRepository(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	if err := st.a.SetTaskStatus(ctx, "a-run", TaskRunning, PhaseImplement, ""); err != nil {
		t.Fatal(err)
	}
	for id, status := range map[string]string{"a-run": TaskRunning, "a-rev": TaskVerified} {
		swrSet(t, st.a, id, "waiting: x")
		if got := swrTask(t, st.a, id); got.Status != status || got.WaitReason != "" {
			t.Errorf("%s: status %s, wait reason %q; want %s without one", id, got.Status, got.WaitReason, status)
		}
	}
	if err := st.a.SetWaitReason(ctx, "none", "waiting: x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown task: %v, want ErrNotFound", err)
	}
	var other *OtherRepoError
	if err := st.a.SetWaitReason(ctx, "b-pending", "waiting: x"); !errors.As(err, &other) {
		t.Errorf("task of another repository: %v, want *OtherRepoError", err)
	}
	if got := swrTask(t, st.b, "b-pending"); got.WaitReason != "" {
		t.Errorf("task of another repository got wait reason %q", got.WaitReason)
	}
}

func TestWaitReasonClearedByEveryStatusChange(t *testing.T) {
	t.Parallel()
	for _, to := range append([]string{TaskPending}, NextTaskStatuses(TaskPending)...) {
		s := repoScopeSetup(t, nil).a
		swrSet(t, s, "a-pending", "waiting: x")
		if err := s.SetTaskStatus(context.Background(), "a-pending", to, "", ""); err != nil {
			t.Fatal(err)
		}
		if got := swrTask(t, s, "a-pending"); got.Status != to || got.WaitReason != "" {
			t.Errorf("set %s: status %s, wait reason %q; want it cleared", to, got.Status, got.WaitReason)
		}
	}
}

func TestWaitReasonClearedByRecoveryOfItsRepository(t *testing.T) {
	t.Parallel()
	st := repoScopeSetup(t, nil)
	swrSet(t, st.a, "a-pending", "waiting: x")
	swrSet(t, st.b, "b-pending", "waiting: y")
	if _, _, err := st.a.RecoverInterrupted(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := swrTask(t, st.a, "a-pending"); got.WaitReason != "" {
		t.Errorf("wait reason = %q after recovery, want none", got.WaitReason)
	}
	if got := swrTask(t, st.b, "b-pending"); got.WaitReason != "waiting: y" {
		t.Errorf("wait reason of another repository's task = %q, want it kept", got.WaitReason)
	}
}

func TestWaitReasonMigrationIsAdditiveAndKeepsTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := t.TempDir() + "/mill.db"
	const before = 40 // the schema version without wait_reason
	if !migrations[before].Additive {
		t.Errorf("migration %d is not additive", before+1)
	}
	old, err := openWith(ctx, path, migrations[:before])
	if err != nil {
		t.Fatal(err)
	}
	reserveGoal(t, old, 1)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s := open(t, path)
	if got := swrTask(t, s, "g1/t0"); got.WaitReason != "" {
		t.Fatalf("wait reason after migrating = %q, want none", got.WaitReason)
	}
	swrSet(t, s, "g1/t0", "waiting: x")
	if got := swrTask(t, s, "g1/t0"); got.WaitReason != "waiting: x" {
		t.Fatalf("wait reason = %q", got.WaitReason)
	}
}
