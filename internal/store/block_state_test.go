package store

import (
	"context"
	"path/filepath"
	"testing"
)

const blockStateAt = "2026-11-21T12:00:00.000000000Z"

// blockStateExec runs q with args on s's database, failing the test on an error.
func blockStateExec(t *testing.T, s *Store, q string, args ...any) {
	t.Helper()
	if _, err := s.DB().ExecContext(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// blockStateTask inserts task id with status and reason as an older mill wrote it.
func blockStateTask(t *testing.T, s *Store, id, status, reason string) {
	t.Helper()
	blockStateExec(t, s, `INSERT INTO tasks (id, title, kind, spec, status, reason, created_at, updated_at)
		VALUES (?, 't', 'implement', 's', ?, ?, ?, ?)`, id, status, reason, blockStateAt, blockStateAt)
}

// blockStateEvent appends a raw event as an older mill recorded it.
func blockStateEvent(t *testing.T, s *Store, kind, goalID, taskID, data string) {
	t.Helper()
	blockStateExec(t, s, `INSERT INTO events (at, kind, goal_id, task_id, data) VALUES (?, ?, NULLIF(?, ''), NULLIF(?, ''), ?)`,
		blockStateAt, kind, goalID, taskID, data)
}

func TestMigrationBackfillsBlockState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	old, err := openWith(ctx, path, migrations[:29])
	if err != nil {
		t.Fatal(err)
	}
	// Restack blocks recorded in the latest status event.
	blockStateTask(t, old, "ev-pub", TaskBlocked, "restack conflicts")
	blockStateEvent(t, old, "task-status", "", "ev-pub", `{"status":"blocked","phase":"","reason":"restack conflicts","restack_from":"published"}`)
	// A restack block replaced by a later block is not one any more.
	blockStateTask(t, old, "ev-stale", TaskBlocked, "rejected")
	blockStateEvent(t, old, "task-status", "", "ev-stale", `{"status":"blocked","restack_from":"verified"}`)
	blockStateEvent(t, old, "task-status", "", "ev-stale", `{"status":"blocked","phase":"","reason":"rejected"}`)
	// Blocks sync recorded before it kept the former status: published when the branch has a
	// published commit, verified otherwise; a keeper reason is not a restack block.
	blockStateTask(t, old, "leg-v", TaskBlocked, "sync: restacking onto origin/main (1234abcd) conflicts in b.txt; the branch is unchanged")
	blockStateTask(t, old, "leg-p", TaskBlocked, "sync: restacking fan-in task onto origin/main (1234abcd) conflicts; the branch is unchanged")
	blockStateExec(t, old, `INSERT INTO branches (task_id, name, base, base_sha, published_sha, updated_at)
		VALUES ('leg-p', 'mill/t/leg-p', 'main', 'b', 'abc', ?)`, blockStateAt)
	blockStateTask(t, old, "keeper", TaskBlocked, "keeper: rebasing onto origin/main (1234abcd) failed at verify: fail")
	// The phase of the latest block survives a reset to pending, not a later verified.
	blockStateTask(t, old, "ph", TaskPending, "retry")
	blockStateEvent(t, old, "task-status", "", "ph", `{"status":"blocked","phase":"merge-check","reason":"x"}`)
	blockStateEvent(t, old, "task-status", "", "ph", `{"status":"pending","phase":"","reason":"retry"}`)
	blockStateTask(t, old, "done", TaskPending, "changes requested")
	blockStateEvent(t, old, "task-status", "", "done", `{"status":"blocked","phase":"verify"}`)
	blockStateEvent(t, old, "task-status", "", "done", `{"status":"verified","phase":""}`)
	blockStateEvent(t, old, "task-status", "", "done", `{"status":"pending","phase":""}`)
	// A corrupt status event does not stop the migration.
	blockStateTask(t, old, "corrupt", TaskBlocked, "x")
	blockStateEvent(t, old, "task-status", "", "corrupt", `not json`)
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
		"ev-pub": TaskPublished, "ev-stale": "", "leg-v": TaskVerified, "leg-p": TaskPublished,
		"keeper": "", "ph": "", "done": "", "corrupt": "",
	} {
		if got, err := s.GetTask(ctx, id); err != nil || got.RestackBlockedFrom != want {
			t.Errorf("%s: blocked from %q (err %v), want %q", id, got.RestackBlockedFrom, err, want)
		}
	}
	for id, want := range map[string]string{"ph": PhaseMergeCheck, "done": "", "corrupt": "", "ev-pub": ""} {
		if got, _, err := s.LastBlockedPhase(ctx, id); err != nil || got != want {
			t.Errorf("%s: last blocked phase %q (err %v), want %q", id, got, err, want)
		}
	}
	var n int
	if err := s.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM deleted_goals WHERE id = 'g7'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("deleted_goals rows for g7 = %d, %v; want 1", n, err)
	}
	g, err := s.CreateGoal(ctx, "after", nil)
	if err != nil || g.ID != "g8" {
		t.Fatalf("CreateGoal = %s, %v; want g8 after the deleted g7", g.ID, err)
	}
}

func TestCreateGoalAfterDeleteDoesNotReuseID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	first, err := s.CreateGoal(ctx, "first", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteDraftGoal(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM deleted_goals WHERE id = ?`, first.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("deleted_goals rows for %s = %d, %v; want 1", first.ID, n, err)
	}
	next, err := s.CreateGoal(ctx, "next", nil)
	if err != nil {
		t.Fatal(err)
	}
	if next.ID == first.ID {
		t.Fatalf("CreateGoal reused the deleted goal's id %s", first.ID)
	}
}

func TestBlockStateFollowsStatusChanges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	if err := s.CreateTask(ctx, spec("t1")); err != nil {
		t.Fatal(err)
	}
	storeSeedStatus(t, s, "t1", TaskPublished)
	if err := s.BlockRestack(ctx, "t1", TaskPublished, "restack conflicts"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetTask(ctx, "t1"); got.RestackBlockedFrom != TaskPublished {
		t.Fatalf("after BlockRestack: blocked from %q, want published", got.RestackBlockedFrom)
	}
	// A reset to pending clears restack_from and keeps the phase of the block.
	if err := s.SetTaskStatus(ctx, "t1", TaskPending, "", "retry"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, "t1", TaskRunning, PhaseImplement, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, "t1", TaskBlocked, PhaseMergeCheck, "merge check failed"); err != nil {
		t.Fatal(err)
	}
	if err := s.RetryTask(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetTask(ctx, "t1")
	phase, _, err := s.LastBlockedPhase(ctx, "t1")
	if err != nil || got.RestackBlockedFrom != "" || phase != PhaseMergeCheck {
		t.Fatalf("after retry: blocked from %q, phase %q (%v); want none, merge-check", got.RestackBlockedFrom, phase, err)
	}
	// Dropping clears it.
	if err := s.SetTaskStatus(ctx, "t1", TaskBlocked, PhaseVerify, "x"); err != nil {
		t.Fatal(err)
	}
	if err := s.DropTask(ctx, "t1", "no longer needed"); err != nil {
		t.Fatal(err)
	}
	if phase, _, err := s.LastBlockedPhase(ctx, "t1"); err != nil || phase != "" {
		t.Fatalf("after drop: phase %q (%v), want none", phase, err)
	}
}
