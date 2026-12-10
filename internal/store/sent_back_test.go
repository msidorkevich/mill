package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// sentBackVerified creates task id and takes it to verified.
func sentBackVerified(t *testing.T, s *Store, id string) {
	t.Helper()
	ctx := context.Background()
	if err := s.CreateTask(ctx, spec(id)); err != nil {
		t.Fatal(err)
	}
	for _, st := range []string{TaskRunning, TaskVerified} {
		if err := s.SetTaskStatus(ctx, id, st, "", ""); err != nil {
			t.Fatalf("%s -> %s: %v", id, st, err)
		}
	}
}

// sentBackGet returns task id, failing the test when it cannot be read.
func sentBackGet(t *testing.T, s *Store, id string) Task {
	t.Helper()
	got, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestRequestChangesMarksTaskSentBackUntilNextStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "mill.db"))
	for _, next := range []string{TaskPending, TaskRunning, TaskBlocked, TaskDropped} {
		id := "t-" + next
		sentBackVerified(t, s, id)
		if sentBackGet(t, s, id).SentBack {
			t.Fatalf("%s is sent back before RequestChanges", id)
		}
		if err := s.RequestChanges(ctx, id, 1, []string{"fix it"}, "changes requested"); err != nil {
			t.Fatal(err)
		}
		got := sentBackGet(t, s, id)
		if !got.SentBack || got.Status != TaskPending || got.Reason != "changes requested" {
			t.Fatalf("after RequestChanges %s = status %s, reason %q, sent back %v; want pending, sent back",
				id, got.Status, got.Reason, got.SentBack)
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "sent_back") || strings.Contains(string(raw), "SentBack") {
			t.Fatalf("task JSON carries the sent-back flag: %s", raw)
		}
		if err := s.SetTaskStatus(ctx, id, next, "", "changes requested"); err != nil {
			t.Fatalf("%s -> %s: %v", id, next, err)
		}
		if got := sentBackGet(t, s, id); got.SentBack {
			t.Fatalf("%s is still sent back after it became %s", id, next)
		}
	}
	// A pending task with the reason text but no RequestChanges is not sent back.
	sentBackVerified(t, s, "by-reason")
	if err := s.SetTaskStatus(ctx, "by-reason", TaskPending, "", "changes requested"); err != nil {
		t.Fatal(err)
	}
	if sentBackGet(t, s, "by-reason").SentBack {
		t.Fatal("a task set pending with the reason 'changes requested' is sent back")
	}
}

func TestMigrationBackfillsSentBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	old, err := openWith(ctx, path, migrations[:30])
	if err != nil {
		t.Fatal(err)
	}
	insert := func(id, status, reason string) {
		t.Helper()
		if _, err := old.DB().ExecContext(ctx, `INSERT INTO tasks (id, title, kind, spec, status, reason, created_at, updated_at)
			VALUES (?, 't', 'implement', 's', ?, ?, ?, ?)`, id, status, reason, blockStateAt, blockStateAt); err != nil {
			t.Fatal(err)
		}
	}
	insert("sent", TaskPending, "changes requested")
	insert("other-reason", TaskPending, "changes requested: rename it")
	insert("retry", TaskPending, "retry")
	insert("blocked", TaskBlocked, "changes requested")
	insert("verified", TaskVerified, "changes requested")
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	s := open(t, path)
	if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, LatestVersion)
	}
	for id, want := range map[string]bool{
		"sent": true, "other-reason": false, "retry": false, "blocked": false, "verified": false,
	} {
		if got := sentBackGet(t, s, id); got.SentBack != want {
			t.Errorf("%s: sent back = %v, want %v", id, got.SentBack, want)
		}
	}
}
