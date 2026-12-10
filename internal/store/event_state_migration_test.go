package store

import (
	"context"
	"path/filepath"
	"testing"
)

// evStateTask inserts task id with status and reason as a v29 mill wrote it.
func evStateTask(t *testing.T, s *Store, id, status, reason string) {
	t.Helper()
	blockStateTask(t, s, id, status, reason)
}

// evStateStatus appends a raw task-status event of task id.
func evStateStatus(t *testing.T, s *Store, id, data string) {
	t.Helper()
	blockStateEvent(t, s, "task-status", "", id, data)
}

// evStateBranch inserts a branch row of task id, published at sha when sha is not empty.
func evStateBranch(t *testing.T, s *Store, id, sha string) {
	t.Helper()
	blockStateExec(t, s, `INSERT INTO branches (task_id, name, base, base_sha, published_sha, updated_at)
		VALUES (?, ?, 'main', 'b', NULLIF(?, ''), ?)`, id, "mill/"+id, sha, blockStateAt)
}

func TestMigrationFromV29KeepsEventDerivedDecisions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	old, err := openWith(ctx, path, migrations[:29])
	if err != nil {
		t.Fatal(err)
	}

	// Restack block recorded in the latest status event.
	evStateTask(t, old, "restack-ev", TaskBlocked, "restack conflicts")
	evStateStatus(t, old, "restack-ev", `{"status":"blocked","phase":"","reason":"restack conflicts","restack_from":"published"}`)

	// Legacy restack blocks: only the reason says so; the published commit decides.
	evStateTask(t, old, "legacy-pub", TaskBlocked, "sync: restacking onto origin/main (1234abcd) conflicts in a.txt; the branch is unchanged")
	evStateBranch(t, old, "legacy-pub", "abc")
	evStateTask(t, old, "legacy-ver", TaskBlocked, "sync: restacking onto origin/main (1234abcd) conflicts in b.txt; the branch is unchanged")

	// Blocked in verify, then reset to pending.
	evStateTask(t, old, "phase", TaskPending, "retry")
	evStateStatus(t, old, "phase", `{"status":"blocked","phase":"verify","reason":"tests failed"}`)
	evStateStatus(t, old, "phase", `{"status":"pending","phase":"","reason":"retry"}`)

	// Published onto main; a publish run printed a PR URL, a later update run printed none.
	evStateTask(t, old, "pub", TaskPublished, "")
	evStateBranch(t, old, "pub", "def")
	blockStateEvent(t, old, "task-published", "", "pub", `{"sha":"def","onto":"main"}`)
	blockStateEvent(t, old, "hook-run", "", "pub", `{"event":"publish","exit_code":0,"timed_out":false,"output_tail":"opened https://example.test/pr/7\n"}`)
	blockStateEvent(t, old, "hook-run", "", "pub", `{"event":"update","exit_code":0,"timed_out":false,"output_tail":"pushed\n"}`)

	// Sent back with the exact reason, and a pending task with a different reason.
	evStateTask(t, old, "sent", TaskPending, "changes requested")
	evStateTask(t, old, "not-sent", TaskPending, "retry")

	// A deleted draft goal.
	blockStateEvent(t, old, "goal-deleted", "g7", "", `{"status":"draft"}`)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	s := open(t, path)
	if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, LatestVersion)
	}
	for id, want := range map[string]string{
		"restack-ev": TaskPublished, "legacy-pub": TaskPublished, "legacy-ver": TaskVerified,
		"phase": "", "pub": "", "sent": "", "not-sent": "",
	} {
		if got, err := s.GetTask(ctx, id); err != nil || got.RestackBlockedFrom != want {
			t.Errorf("%s: restack blocked from %q (err %v), want %q", id, got.RestackBlockedFrom, err, want)
		}
	}
	for id, want := range map[string]string{"phase": PhaseVerify, "restack-ev": "", "sent": ""} {
		if got, _, err := s.LastBlockedPhase(ctx, id); err != nil || got != want {
			t.Errorf("%s: last blocked phase %q (err %v), want %q", id, got, err, want)
		}
	}
	for id, want := range map[string]bool{"sent": true, "not-sent": false, "phase": false} {
		if got, err := s.GetTask(ctx, id); err != nil || got.SentBack != want {
			t.Errorf("%s: sent back = %v (err %v), want %v", id, got.SentBack, err, want)
		}
	}
	b, err := s.GetBranch(ctx, "pub")
	if err != nil {
		t.Fatal(err)
	}
	if b.PublishedOnto != "main" || b.PRURL != "https://example.test/pr/7" {
		t.Errorf("pub: published_onto %q, pr_url %q; want main, https://example.test/pr/7", b.PublishedOnto, b.PRURL)
	}
	g, err := s.CreateGoal(ctx, "after", nil)
	if err != nil || g.ID != "g8" {
		t.Fatalf("CreateGoal = %s, %v; want g8 after the deleted g7", g.ID, err)
	}
}
