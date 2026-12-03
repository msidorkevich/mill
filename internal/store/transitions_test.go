package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

var allTaskStatuses = []string{TaskPending, TaskRunning, TaskVerified, TaskPublished, TaskLanded,
	TaskBlocked, TaskFailed, TaskDropped}

func TestLegalTaskTransitionAcceptsSameStatus(t *testing.T) {
	for _, st := range allTaskStatuses {
		if !LegalTaskTransition(st, st) {
			t.Errorf("%s -> %s refused", st, st)
		}
	}
}

func TestLegalTaskTransitionFollowsHarnessFlows(t *testing.T) {
	for _, c := range []struct {
		from, to string
		want     bool
	}{
		{TaskPending, TaskRunning, true},
		{TaskRunning, TaskVerified, true},
		{TaskRunning, TaskFailed, true},
		{TaskRunning, TaskBlocked, true},
		{TaskRunning, TaskPending, true},
		{TaskVerified, TaskPublished, true},
		{TaskVerified, TaskLanded, true},
		{TaskPublished, TaskLanded, true},
		{TaskVerified, TaskBlocked, true},
		{TaskPublished, TaskBlocked, true},
		{TaskBlocked, TaskVerified, true},
		{TaskBlocked, TaskPublished, true},
		{TaskBlocked, TaskLanded, true},
		{TaskVerified, TaskPending, true},
		{TaskPublished, TaskPending, true},
		{TaskFailed, TaskPending, true},
		{TaskBlocked, TaskPending, true},
		{TaskBlocked, TaskDropped, true},
		{TaskPending, TaskDropped, true},
		{TaskDropped, TaskPending, false},
		{TaskDropped, TaskRunning, false},
		{TaskDropped, TaskBlocked, false},
		{TaskLanded, TaskRunning, false},
		{TaskLanded, TaskDropped, false},
		{TaskVerified, TaskDropped, false},
		{TaskRunning, TaskDropped, false},
		{TaskFailed, TaskVerified, false},
		{TaskPending, "nonsense", false},
	} {
		if got := LegalTaskTransition(c.from, c.to); got != c.want {
			t.Errorf("LegalTaskTransition(%s, %s) = %v, want %v", c.from, c.to, got, c.want)
		}
	}
}

// droppedTask creates a task and drops it.
func droppedTask(t *testing.T, s *Store, id string) {
	t.Helper()
	ctx := context.Background()
	if err := s.CreateTask(ctx, spec(id)); err != nil {
		t.Fatal(err)
	}
	if err := s.DropTask(ctx, id, "not needed"); err != nil {
		t.Fatal(err)
	}
}

type taskSnapshot struct {
	status, phase, reason, updated string
	events                         int
}

func snapshotTask(t *testing.T, s *Store, id string) taskSnapshot {
	t.Helper()
	var snap taskSnapshot
	if err := s.DB().QueryRowContext(context.Background(),
		`SELECT status, phase, reason, updated_at FROM tasks WHERE id = ?`, id).
		Scan(&snap.status, &snap.phase, &snap.reason, &snap.updated); err != nil {
		t.Fatal(err)
	}
	if err := s.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM events`).Scan(&snap.events); err != nil {
		t.Fatal(err)
	}
	return snap
}

func assertRefused(t *testing.T, err error, id, from, to string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s -> %s accepted, want refused", from, to)
	}
	want := "task " + id + ": cannot change status from " + from + " to " + to
	if !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("error = %v, want it to contain %q", err, want)
	}
}

func TestSetTaskStatusRefusesIllegalTransitionAndChangesNothing(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "mill.db"))
	droppedTask(t, s, "t1")
	before := snapshotTask(t, s, "t1")
	err := s.SetTaskStatus(context.Background(), "t1", TaskPending, "", "retry")
	assertRefused(t, err, "t1", TaskDropped, TaskPending)
	if after := snapshotTask(t, s, "t1"); after != before {
		t.Fatalf("task or events changed: before %+v, after %+v", before, after)
	}
}

func TestBlockRestackRefusesIllegalTransitionAndChangesNothing(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "mill.db"))
	droppedTask(t, s, "t1")
	before := snapshotTask(t, s, "t1")
	err := s.BlockRestack(context.Background(), "t1", TaskVerified, "conflict")
	assertRefused(t, err, "t1", TaskDropped, TaskBlocked)
	if after := snapshotTask(t, s, "t1"); after != before {
		t.Fatalf("task or events changed: before %+v, after %+v", before, after)
	}
}

func TestRejectTaskRefusesDroppedTaskAndChangesNothing(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "mill.db"))
	droppedTask(t, s, "t1")
	before := snapshotTask(t, s, "t1")
	_, err := s.RejectTask(context.Background(), "t1", "bad")
	assertRefused(t, err, "t1", TaskDropped, TaskBlocked)
	if after := snapshotTask(t, s, "t1"); after != before {
		t.Fatalf("task or events changed: before %+v, after %+v", before, after)
	}
}

func TestRequestChangesRefusesDroppedTaskAndRecordsNoEvent(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "mill.db"))
	droppedTask(t, s, "t1")
	before := snapshotTask(t, s, "t1")
	err := s.RequestChanges(context.Background(), "t1", 1, []string{"fix it"}, "changes requested")
	assertRefused(t, err, "t1", TaskDropped, TaskPending)
	if after := snapshotTask(t, s, "t1"); after != before {
		t.Fatalf("task or events changed: before %+v, after %+v", before, after)
	}
}

func TestSetTaskStatusOfMissingTaskIsNotFound(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "mill.db"))
	err := s.SetTaskStatus(context.Background(), "nope", TaskRunning, "", "")
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "task nope") {
		t.Fatalf("error = %v, want task nope: ErrNotFound", err)
	}
}

func TestSetTaskStatusAcceptsSameStatus(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "mill.db"))
	ctx := context.Background()
	if err := s.CreateTask(ctx, spec("t1")); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{PhasePrepare, PhaseImplement} {
		if err := s.SetTaskStatus(ctx, "t1", TaskRunning, phase, ""); err != nil {
			t.Fatalf("running (%s): %v", phase, err)
		}
	}
	got, err := s.GetTask(ctx, "t1")
	if err != nil || got.Status != TaskRunning || got.Phase != PhaseImplement {
		t.Fatalf("task = %+v, %v; want running in %s", got, err, PhaseImplement)
	}
}

func TestSetTaskStatusPendingClearsApprovalAndBlockRestackKeepsIt(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "mill.db"))
	ctx := context.Background()
	verifiedTask(t, s, "kept")
	approve(t, s, "kept", 1)
	if err := s.BlockRestack(ctx, "kept", TaskVerified, "conflict"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetTask(ctx, "kept"); err != nil || !got.Approved {
		t.Fatalf("after BlockRestack: %+v, %v; want approval kept", got, err)
	}

	verifiedTask(t, s, "cleared")
	approve(t, s, "cleared", 1)
	if err := s.SetTaskStatus(ctx, "cleared", TaskPending, "", "retry"); err != nil {
		t.Fatal(err)
	}
	assertCleared(t, s, "cleared")
}
