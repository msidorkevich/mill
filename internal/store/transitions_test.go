package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

var allTaskStatuses = []string{TaskPending, TaskRunning, TaskVerified, TaskPublished, TaskCIGreen,
	TaskCIRed, TaskMergeable, TaskLanded, TaskBlocked, TaskFailed, TaskDropped}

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
		{TaskPending, TaskLanded, true},
		{TaskRunning, TaskLanded, true},
		{TaskFailed, TaskLanded, true},
		{TaskDropped, TaskPending, false},
		{TaskDropped, TaskRunning, false},
		{TaskDropped, TaskBlocked, false},
		{TaskLanded, TaskRunning, false},
		{TaskLanded, TaskDropped, false},
		{TaskVerified, TaskDropped, false},
		{TaskRunning, TaskDropped, false},
		{TaskFailed, TaskVerified, false},
		{TaskVerified, TaskFailed, false},
		{TaskPending, "nonsense", false},
		{TaskPublished, TaskCIGreen, true},
		{TaskPublished, TaskCIRed, true},
		{TaskCIGreen, TaskCIRed, true},
		{TaskCIRed, TaskCIGreen, true},
		{TaskCIGreen, TaskPublished, true},
		{TaskCIGreen, TaskRunning, true},
		{TaskCIGreen, TaskVerified, true},
		{TaskCIGreen, TaskLanded, true},
		{TaskCIGreen, TaskBlocked, true},
		{TaskCIGreen, TaskPending, true},
		{TaskCIRed, TaskPublished, true},
		{TaskCIRed, TaskRunning, true},
		{TaskCIRed, TaskVerified, true},
		{TaskCIRed, TaskLanded, true},
		{TaskCIRed, TaskBlocked, true},
		{TaskCIRed, TaskPending, true},
		{TaskBlocked, TaskCIGreen, true},
		{TaskBlocked, TaskCIRed, true},
		{TaskPending, TaskCIGreen, false},
		{TaskPending, TaskCIRed, false},
		{TaskRunning, TaskCIGreen, false},
		{TaskRunning, TaskCIRed, false},
		{TaskVerified, TaskCIGreen, false},
		{TaskVerified, TaskCIRed, false},
		{TaskFailed, TaskCIGreen, false},
		{TaskFailed, TaskCIRed, false},
		{TaskLanded, TaskCIGreen, false},
		{TaskLanded, TaskCIRed, false},
		{TaskDropped, TaskCIGreen, false},
		{TaskDropped, TaskCIRed, false},
	} {
		if got := LegalTaskTransition(c.from, c.to); got != c.want {
			t.Errorf("LegalTaskTransition(%s, %s) = %v, want %v", c.from, c.to, got, c.want)
		}
	}
}

func TestMergeableIsReachedOnlyFromCIGreenAndBlocked(t *testing.T) {
	from := []string{TaskMergeable, TaskCIGreen, TaskBlocked}
	to := []string{TaskMergeable, TaskRunning, TaskVerified, TaskLanded, TaskBlocked, TaskPending, TaskCIRed, TaskPublished}
	for _, st := range allTaskStatuses {
		if got, want := LegalTaskTransition(st, TaskMergeable), slices.Contains(from, st); got != want {
			t.Errorf("LegalTaskTransition(%s, mergeable) = %v, want %v", st, got, want)
		}
		if got, want := LegalTaskTransition(TaskMergeable, st), slices.Contains(to, st); got != want {
			t.Errorf("LegalTaskTransition(mergeable, %s) = %v, want %v", st, got, want)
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
	_, err := s.RejectTask(context.Background(), Claimer{}, "t1", "bad")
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

// transitionTestStatuses returns every status of the transition table, sorted.
func transitionTestStatuses() []string {
	var out []string
	for s := range taskTransitions {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// transitionTestTask creates task id and puts it in status from, walking allowed transitions.
func transitionTestTask(t *testing.T, s *Store, id, from string) {
	t.Helper()
	ctx := context.Background()
	if err := s.CreateTask(ctx, spec(id)); err != nil {
		t.Fatal(err)
	}
	if from == TaskPending {
		return
	}
	storeSeedStatus(t, s, id, from)
}

func transitionTestStatusEvents(t *testing.T, s *Store, id string) int {
	t.Helper()
	return len(eventsOfKind(t, s, id, "task-status"))
}

func TestTaskStatusTransitionsFollowTable(t *testing.T) {
	ctx := context.Background()
	n := 0
	for _, from := range transitionTestStatuses() {
		for _, to := range taskTransitions[from] {
			n++
			t.Run(from+"->"+to, func(t *testing.T) {
				s := newStore(t)
				transitionTestTask(t, s, "t1", from)
				before := transitionTestStatusEvents(t, s, "t1")
				if err := s.SetTaskStatus(ctx, "t1", to, "new phase", "new reason"); err != nil {
					t.Fatalf("%s -> %s refused: %v", from, to, err)
				}
				got, err := s.GetTask(ctx, "t1")
				if err != nil {
					t.Fatal(err)
				}
				if got.Status != to || got.Phase != "new phase" || got.Reason != "new reason" {
					t.Fatalf("task = %s/%s/%s, want %s/new phase/new reason", got.Status, got.Phase, got.Reason, to)
				}
				if after := transitionTestStatusEvents(t, s, "t1"); after != before+1 {
					t.Fatalf("task-status events = %d, want %d", after, before+1)
				}
			})
		}
	}
	if n == 0 {
		t.Fatal("the transition table is empty")
	}
}

func TestIllegalTaskStatusTransitionIsRefused(t *testing.T) {
	ctx := context.Background()
	// Every pair the table does not allow, which includes landed->running, dropped->pending
	// and failed->verified.
	type pair struct{ from, to string }
	var pairs []pair
	for _, from := range transitionTestStatuses() {
		for _, to := range transitionTestStatuses() {
			if !LegalTaskTransition(from, to) {
				pairs = append(pairs, pair{from, to})
			}
		}
	}
	for _, want := range []pair{{TaskLanded, TaskRunning}, {TaskDropped, TaskPending}, {TaskFailed, TaskVerified},
		{TaskPending, TaskVerified}, {TaskPending, TaskPublished}, {TaskPending, TaskFailed},
		{TaskLanded, TaskVerified}, {TaskLanded, TaskPending}} {
		found := false
		for _, p := range pairs {
			found = found || p == want
		}
		if !found {
			t.Fatalf("%s -> %s is allowed by the table, want it refused", want.from, want.to)
		}
	}
	for _, p := range pairs {
		t.Run(p.from+"->"+p.to, func(t *testing.T) {
			s := newStore(t)
			transitionTestTask(t, s, "t1", p.from)
			// Give the task an approval directly, so a refused pending write that cleared it shows.
			if _, err := s.DB().ExecContext(ctx,
				`UPDATE tasks SET approved_at = '2026-01-01T00:00:00Z', approved_attempt = 1 WHERE id = ?`, "t1"); err != nil {
				t.Fatal(err)
			}
			beforeTask, err := s.GetTask(ctx, "t1")
			if err != nil {
				t.Fatal(err)
			}
			beforeEvents, err := s.TaskEvents(ctx, "t1")
			if err != nil {
				t.Fatal(err)
			}
			err = s.SetTaskStatus(ctx, "t1", p.to, "new phase", "new reason")
			if err == nil {
				t.Fatalf("%s -> %s was accepted", p.from, p.to)
			}
			for _, w := range []string{"t1", p.from, p.to} {
				if !strings.Contains(err.Error(), w) {
					t.Fatalf("error %q does not name %q", err, w)
				}
			}
			got, err := s.GetTask(ctx, "t1")
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != beforeTask.Status || got.Phase != beforeTask.Phase || got.Reason != beforeTask.Reason {
				t.Fatalf("task changed: %s/%s/%s, was %s/%s/%s", got.Status, got.Phase, got.Reason,
					beforeTask.Status, beforeTask.Phase, beforeTask.Reason)
			}
			afterEvents, err := s.TaskEvents(ctx, "t1")
			if err != nil {
				t.Fatal(err)
			}
			if len(afterEvents) != len(beforeEvents) {
				t.Fatalf("events = %d, want %d: a refused change recorded one", len(afterEvents), len(beforeEvents))
			}
			if !got.Approved || got.ApprovedAttempt != 1 {
				t.Fatalf("approval cleared by a refused change: %+v", got)
			}
		})
	}
}

func TestSameStatusWriteIsAllowed(t *testing.T) {
	ctx := context.Background()
	for _, status := range transitionTestStatuses() {
		t.Run(status, func(t *testing.T) {
			s := newStore(t)
			transitionTestTask(t, s, "t1", status)
			if err := s.SetTaskStatus(ctx, "t1", status, "other phase", "seed reason"); err != nil {
				t.Fatalf("phase change within %s refused: %v", status, err)
			}
			got, err := s.GetTask(ctx, "t1")
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != status || got.Phase != "other phase" || got.Reason != "seed reason" {
				t.Fatalf("task = %s/%s/%s after phase change", got.Status, got.Phase, got.Reason)
			}
			if err := s.SetTaskStatus(ctx, "t1", status, "other phase", "other reason"); err != nil {
				t.Fatalf("reason change within %s refused: %v", status, err)
			}
			got, err = s.GetTask(ctx, "t1")
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != status || got.Phase != "other phase" || got.Reason != "other reason" {
				t.Fatalf("task = %s/%s/%s after reason change", got.Status, got.Phase, got.Reason)
			}
		})
	}
}

func TestVerifiedCannotBecomeFailed(t *testing.T) {
	ctx := context.Background()
	if LegalTaskTransition(TaskVerified, TaskFailed) {
		t.Fatal("LegalTaskTransition(verified, failed) = true, want false")
	}
	s := newStore(t)
	transitionTestTask(t, s, "t1", TaskVerified)
	if err := s.SetTaskStatus(ctx, "t1", TaskFailed, "", "mill error"); err == nil {
		t.Fatal("SetTaskStatus(verified -> failed) succeeded, want it refused")
	}
	got, err := s.GetTask(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != TaskVerified {
		t.Fatalf("status after a refused verified -> failed = %s, want verified", got.Status)
	}
}
