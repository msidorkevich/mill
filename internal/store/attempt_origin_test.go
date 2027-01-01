package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// originAttempts maps "role#n" to the origin of each of the task's attempts.
func originAttempts(t *testing.T, s *Store, taskID string) map[string]string {
	t.Helper()
	as, err := s.Attempts(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, a := range as {
		out[a.Role+"#"+string(rune('0'+a.N))] = a.Origin
	}
	return out
}

func originNewTask(t *testing.T, s *Store, id string) {
	t.Helper()
	if err := s.CreateTask(context.Background(), spec(id)); err != nil {
		t.Fatal(err)
	}
}

func originExec(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.DB().Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func TestStartAttemptRecordsRunOrigin(t *testing.T) {
	t.Parallel()
	s := openMigrated(t, filepath.Join(t.TempDir(), "mill.db"))
	originNewTask(t, s, "t1")
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM pragma_table_info('attempts') WHERE name = 'origin'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("attempts.origin columns = %d, %v; want 1", n, err)
	}
	if _, err := s.StartAttempt(context.Background(), "t1", 1, RoleImplementer); err != nil {
		t.Fatal(err)
	}
	if got := originAttempts(t, s, "t1")["implementer#1"]; got != OriginRun {
		t.Fatalf("origin = %q, want %q", got, OriginRun)
	}
}

func TestStartAttemptOriginRecordsAndUpdatesOrigin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	originNewTask(t, s, "t1")
	id, err := s.StartAttemptOrigin(ctx, "t1", 1, RoleImplementer, OriginKeepFix)
	if err != nil {
		t.Fatal(err)
	}
	if got := originAttempts(t, s, "t1")["implementer#1"]; got != OriginKeepFix {
		t.Fatalf("origin = %q, want %q", got, OriginKeepFix)
	}
	// The row is still running, so a restart reuses it and takes the new origin.
	id2, err := s.StartAttemptOrigin(ctx, "t1", 1, RoleImplementer, OriginKeepCIFix)
	if err != nil {
		t.Fatal(err)
	}
	if id2 != id {
		t.Fatalf("restart id = %d, want reused row %d", id2, id)
	}
	if got := originAttempts(t, s, "t1")["implementer#1"]; got != OriginKeepCIFix {
		t.Fatalf("origin after restart = %q, want %q", got, OriginKeepCIFix)
	}
}

func TestStartAttemptOriginRefusesUnknownOrigin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	originNewTask(t, s, "t1")
	for _, origin := range []string{"", "bogus"} {
		_, err := s.StartAttemptOrigin(ctx, "t1", 1, RoleImplementer, origin)
		if err == nil {
			t.Fatalf("origin %q: no error", origin)
		}
		for _, v := range []string{OriginRun, OriginKeepCIFix, OriginKeepFix, OriginKeepResolve, OriginResolve} {
			if !strings.Contains(err.Error(), v) {
				t.Fatalf("origin %q: error %q does not name %q", origin, err, v)
			}
		}
	}
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM attempts`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("attempt rows = %d, %v; want 0", n, err)
	}
}

func TestOriginMigrationIsAdditiveAndLatest(t *testing.T) {
	t.Parallel()
	if LatestVersion < 19 {
		t.Fatalf("LatestVersion = %d, want at least 19", LatestVersion)
	}
	if !migrations[18].Additive {
		t.Fatal("migration 19 is not marked Additive")
	}
}

func TestMigrationBackfillsCIFixOrigin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	old, err := openWith(ctx, path, migrations[:18])
	if err != nil {
		t.Fatal(err)
	}
	originNewTask(t, old, "t1")
	originNewTask(t, old, "t2")
	ins := `INSERT INTO attempts (task_id, n, role, status, started_at) VALUES (?, ?, ?, 'ok', ?)`
	// t1: attempt 1 ran before the CI fix; attempt 2 is the CI fix, started in the same
	// second as the event (written in the older RFC3339 form without a fraction); attempt 3
	// came later and is not the fix.
	originExec(t, old, ins, "t1", 1, RoleImplementer, "2026-11-21T12:00:01.000000000Z")
	originExec(t, old, ins, "t1", 1, "verifier", "2026-11-21T12:00:02.000000000Z")
	originExec(t, old, `INSERT INTO events (at, kind, task_id) VALUES ('2026-11-21T12:00:05Z', 'ci-fix-started', 't1')`)
	originExec(t, old, ins, "t1", 2, RoleImplementer, "2026-11-21T12:00:05.000000000Z")
	originExec(t, old, ins, "t1", 2, "verifier", "2026-11-21T12:00:06.000000000Z")
	originExec(t, old, ins, "t1", 3, "fixer", "2026-11-21T12:00:07.000000000Z")
	originExec(t, old, ins, "t1", 3, "verifier", "2026-11-21T12:00:08.000000000Z")
	// t2: a resolver attempt, and an event in the current fixed-width form with no attempt
	// after it.
	originExec(t, old, ins, "t2", 1, "resolver", "2026-11-21T12:00:01.000000000Z")
	originExec(t, old, ins, "t2", 1, RoleImplementer, "2026-11-21T12:00:02.000000000Z")
	originExec(t, old, `INSERT INTO events (at, kind, task_id) VALUES ('2026-11-21T12:00:03.000000000Z', 'ci-fix-started', 't2')`)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	s := open(t, path)
	if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, LatestVersion)
	}
	want := map[string]map[string]string{
		"t1": {
			"implementer#1": OriginRun, "verifier#1": OriginRun,
			"implementer#2": OriginKeepCIFix, "verifier#2": OriginKeepCIFix,
			"fixer#3": OriginRun, "verifier#3": OriginRun,
		},
		"t2": {"resolver#1": OriginResolve, "implementer#1": OriginRun},
	}
	for task, w := range want {
		got := originAttempts(t, s, task)
		if len(got) != len(w) {
			t.Fatalf("%s origins = %v, want %v", task, got, w)
		}
		for k, v := range w {
			if got[k] != v {
				t.Fatalf("%s origins = %v, want %v", task, got, w)
			}
		}
	}
}
