package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// branchStateRow inserts a task and its branch row through db at schema version 31.
func branchStateRow(t *testing.T, s *Store, id string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO tasks (id, title, kind, spec, status, created_at, updated_at)
		VALUES (?, 't', 'implement', 's', 'published', ?, ?)`, id, blockStateAt, blockStateAt); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO branches (task_id, name, base, base_sha, updated_at)
		VALUES (?, ?, 'main', 'abc', ?)`, id, "mill/"+id, blockStateAt); err != nil {
		t.Fatal(err)
	}
}

// branchStateEvent appends a raw event of task id with data as stored.
func branchStateEvent(t *testing.T, s *Store, kind, id, data string) {
	t.Helper()
	if _, err := s.DB().ExecContext(context.Background(), `INSERT INTO events (at, kind, task_id, data) VALUES (?, ?, ?, ?)`,
		blockStateAt, kind, id, data); err != nil {
		t.Fatal(err)
	}
}

func branchStateGet(t *testing.T, s *Store, id string) Branch {
	t.Helper()
	b, err := s.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestMigrationBackfillsBranchPublishState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	old, err := openWith(ctx, path, migrations[:31])
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"stacked", "no-onto", "updated", "none"} {
		branchStateRow(t, old, id)
	}
	ev := func(kind, id, data string) { branchStateEvent(t, old, kind, id, data) }
	// stacked: republished onto a parent; later runs failed, timed out, printed nothing or
	// were not publish or update runs.
	ev("task-published", "stacked", `{"sha":"s1","onto":"main"}`)
	ev("hook-run", "stacked", `{"event":"publish","exit_code":0,"timed_out":false,"output_tail":"opened https://example.test/pr/1."}`)
	ev("task-published", "stacked", `{"sha":"s2","onto":"review/g1/a"}`)
	ev("hook-run", "stacked", `{"event":"update","exit_code":0,"timed_out":false,"output_tail":"pushed\n"}`)
	ev("hook-run", "stacked", `{"event":"update","exit_code":1,"timed_out":false,"output_tail":"https://example.test/bad"}`)
	ev("hook-run", "stacked", `{"event":"publish","exit_code":0,"timed_out":true,"output_tail":"https://example.test/late"}`)
	ev("hook-run", "stacked", `{"event":"status","exit_code":0,"timed_out":false,"output_tail":"https://example.test/status"}`)
	// no-onto: published before onto was recorded; a corrupt hook-run event is skipped.
	ev("task-published", "no-onto", `{"sha":"s1"}`)
	ev("hook-run", "no-onto", `garbage`)
	// updated: a newer successful update run printed a new URL; the latest task-published
	// event is corrupt.
	ev("task-published", "updated", `{"sha":"s1","onto":"main"}`)
	ev("hook-run", "updated", `{"event":"publish","exit_code":0,"timed_out":false,"output_tail":"https://example.test/pr/3"}`)
	ev("hook-run", "updated", `{"event":"update","exit_code":0,"timed_out":false,"output_tail":"see https://example.test/pr/9 and https://example.test/pr/10;"}`)
	ev("task-published", "updated", `not json`)
	// A hook run of a task without a branch row changes nothing.
	ev("hook-run", "ghost", `{"event":"publish","exit_code":0,"timed_out":false,"output_tail":"https://example.test/pr/5"}`)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	s := open(t, path)
	if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, LatestVersion)
	}
	for id, want := range map[string][2]string{
		"stacked": {"review/g1/a", "https://example.test/pr/1"},
		"no-onto": {"", ""},
		"updated": {"", "https://example.test/pr/10"},
		"none":    {"", ""},
	} {
		b := branchStateGet(t, s, id)
		if b.PublishedOnto != want[0] || b.PRURL != want[1] {
			t.Errorf("%s: published_onto %q, pr_url %q; want %q, %q", id, b.PublishedOnto, b.PRURL, want[0], want[1])
		}
	}
	if _, min := readMinReader(t, s); min < 32 {
		t.Errorf("min_reader = %d after migration 32, want at least 32 (not additive)", min)
	}
}

func TestRecordHookRunWithURLFailsWithoutBranchRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "mill.db"))
	err := s.RecordHookRun(ctx, "g1", "g1/a", HookRunData{Event: "publish", OutputTail: "https://example.test/pr/1"})
	if err == nil || !strings.Contains(err.Error(), "g1/a") {
		t.Fatalf("RecordHookRun = %v; want an error naming g1/a", err)
	}
	// A run that printed no URL records no PR URL, so it needs no branch row.
	if err := s.RecordHookRun(ctx, "g1", "g1/a", HookRunData{Event: "publish", OutputTail: "pushed"}); err != nil {
		t.Fatalf("RecordHookRun without a URL = %v", err)
	}
}
