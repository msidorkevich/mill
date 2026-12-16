package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
)

var smpClaimer = Claimer{Owner: "o1", PID: 101, Command: "run", Executable: "mill"}

// smpClaimed opens a store with task "a" claimed by smpClaimer; the pids in dead are dead.
func smpClaimed(t *testing.T, dead map[int]bool) *Store {
	t.Helper()
	s := claimStore(t, dead, "a")
	if err := s.ClaimTasks(context.Background(), smpClaimer, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	return s
}

func smpWantPhase(t *testing.T, s *Store, phase, logDir string) {
	t.Helper()
	claims, err := s.ClaimedTasks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	c, ok := claims["a"]
	if !ok || c.MovePhase != phase || c.MoveLogDir != logDir {
		t.Fatalf("claim = %+v (listed %v); want move phase %q, log dir %q", c, ok, phase, logDir)
	}
}

func TestSetMovePhaseIsListedAndLeavesTaskUnchanged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := smpClaimed(t, nil)
	before, err := s.GetTask(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	count := func() (n int) {
		if err := s.DB().QueryRow(`SELECT count(*) FROM events`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	events := count()

	if err := s.SetMovePhase(ctx, "a", MovePhaseGating, "/logs/1"); err != nil {
		t.Fatal(err)
	}
	smpWantPhase(t, s, "gating after rebase", "/logs/1")
	if err := s.AdvanceMovePhase(ctx, "a", MovePhaseRepublishing, "/logs/2"); err != nil {
		t.Fatal(err)
	}
	smpWantPhase(t, s, "re-publishing", "/logs/2")
	// The same claimer claiming again keeps the phase.
	if err := s.ClaimTasks(ctx, smpClaimer, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	smpWantPhase(t, s, "re-publishing", "/logs/2")
	if err := s.SetMovePhase(ctx, "a", "", "/ignored"); err != nil {
		t.Fatal(err)
	}
	smpWantPhase(t, s, "", "")

	after, err := s.GetTask(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Errorf("task changed:\n%+v\nwas\n%+v", after, before)
	}
	if n := count(); n != events {
		t.Errorf("events = %d, want %d", n, events)
	}
}

func TestAdvanceMovePhaseWithoutMovePhaseChangesNothing(t *testing.T) {
	t.Parallel()
	s := smpClaimed(t, nil)
	if err := s.AdvanceMovePhase(context.Background(), "a", MovePhaseVerifying, "/logs"); err != nil {
		t.Fatal(err)
	}
	smpWantPhase(t, s, "", "")
}

func TestReleasingClaimEndsMovePhase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := smpClaimed(t, nil)
	if err := s.SetMovePhase(ctx, "a", MovePhaseWaitingForSlot, "/logs"); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseClaims(ctx, smpClaimer, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if claims, err := s.ClaimedTasks(ctx); err != nil || len(claims) != 0 {
		t.Fatalf("claims after release = %+v, %v; want none", claims, err)
	}
	if err := s.ClaimTasks(ctx, smpClaimer, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	smpWantPhase(t, s, "", "")
}

func TestDeadProcessEndsMovePhase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dead := map[int]bool{}
	s := smpClaimed(t, dead)
	if err := s.SetMovePhase(ctx, "a", MovePhaseGating, "/logs"); err != nil {
		t.Fatal(err)
	}
	dead[smpClaimer.PID] = true
	if claims, err := s.ClaimedTasks(ctx); err != nil || len(claims) != 0 {
		t.Fatalf("claims of a dead process = %+v, %v; want none", claims, err)
	}
}

func TestMovePhaseOfUnclaimedTaskRecordsNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a")
	if err := s.SetMovePhase(ctx, "a", MovePhaseGating, "/logs"); err != nil {
		t.Fatal(err)
	}
	if err := s.AdvanceMovePhase(ctx, "a", MovePhaseVerifying, "/logs"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.DB().QueryRow(`SELECT count(*) FROM task_claims`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("claim rows = %d, %v; want 0", n, err)
	}
}

func TestMovePhaseReturnsDatabaseError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := smpClaimed(t, nil)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMovePhase(ctx, "a", MovePhaseGating, ""); err == nil {
		t.Error("SetMovePhase on a closed store returned nil")
	}
	if err := s.AdvanceMovePhase(ctx, "a", MovePhaseGating, ""); err == nil {
		t.Error("AdvanceMovePhase on a closed store returned nil")
	}
}

func TestMovePhaseTextsNameBaseAndFiles(t *testing.T) {
	t.Parallel()
	if got := MovePhaseRebasing("main"); got != "rebasing onto main" {
		t.Errorf("MovePhaseRebasing = %q", got)
	}
	if got := MovePhaseResolving([]string{"a.go", "b.go"}); got != "resolving conflicts in a.go, b.go" {
		t.Errorf("MovePhaseResolving = %q", got)
	}
}

func TestMigrationAddsEmptyMovePhaseToExistingClaims(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	// The move phase columns are the latest migration.
	i := LatestVersion - 1
	if !migrations[i].Additive {
		t.Fatalf("migration %d (move phase) is not marked Additive", i+1)
	}
	old, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatal(err)
	}
	if err := old.CreateTask(ctx, spec("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := old.DB().ExecContext(ctx, `INSERT INTO task_claims (task_id, owner, pid, command, executable, claimed_at)
		VALUES ('a', 'o1', 101, 'run', 'mill', '2026-01-01T00:00:00.000000000Z')`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path, Options{ClaimAlive: func(TaskClaim) (bool, error) { return true, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	smpWantPhase(t, s, "", "")
}
