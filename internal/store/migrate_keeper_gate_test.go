package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestMigrationEndsKeeperGateCommands(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	old, err := openWith(ctx, path, migrations[:55])
	if err != nil {
		t.Fatal(err)
	}
	rows := []struct{ kind, key, status, outcome string }{
		{"keeper-gate", "keeper-gate a", "queued", ""},
		{"keeper-gate", "keeper-gate b", "running", ""},
		{"keeper-gate", "keeper-gate c", "done", "ok"},
		{"ci-fix", "ci-fix a", "queued", ""},
		{"retry-held", "retry-held b", "running", ""},
	}
	for _, r := range rows {
		if _, err := old.DB().Exec(`INSERT INTO commands (kind, key, status, outcome, queued_at, ended_at)
			VALUES (?, ?, ?, ?, ?, NULLIF(?, ''))`, r.kind, r.key, r.status, r.outcome, "2026-01-01T00:00:00.000000000Z",
			map[bool]string{true: "2026-01-02T00:00:00.000000000Z"}[r.status == "done"]); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s := open(t, path)
	const reason = "replaced by the gate command; the next pass queues it again"
	for _, r := range rows {
		var status, outcome string
		var ended *string
		if err := s.DB().QueryRow(`SELECT status, outcome, ended_at FROM commands WHERE key = ?`, r.key).
			Scan(&status, &outcome, &ended); err != nil {
			t.Fatal(err)
		}
		switch {
		case r.kind == "keeper-gate" && (r.status == "queued" || r.status == "running"):
			if status != "skipped" || outcome != reason || ended == nil || *ended == "" {
				t.Errorf("%s: status %q outcome %q ended %v; want skipped, %q, an end time", r.key, status, outcome, ended, reason)
			}
		default:
			if status != r.status || outcome != r.outcome || (ended != nil) != (r.status == "done") {
				t.Errorf("%s changed: status %q outcome %q ended %v", r.key, status, outcome, ended)
			}
		}
	}
}
