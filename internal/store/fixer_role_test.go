package store

import (
	"context"
	"testing"
)

// Attempts recorded with the retired role "fixer" (stored by earlier mills) still load.
func TestStoredFixerRoleAttemptsStillLoad(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	id := goalStatsGoalTask(t, s, "a")
	ins := `INSERT INTO attempts (task_id, n, role, status, started_at, ended_at, cost_usd)
		VALUES (?, ?, 'fixer', ?, '2026-11-21T12:00:00.000000000Z', ?, 0.25)`
	if _, err := s.DB().ExecContext(ctx, ins, id, 1, "ok", "2026-11-21T12:01:00.000000000Z"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, ins, id, 2, AttemptRunning, nil); err != nil {
		t.Fatal(err)
	}

	atts, err := s.Attempts(ctx, id)
	if err != nil {
		t.Fatalf("Attempts with a fixer row: %v", err)
	}
	if len(atts) != 2 || atts[0].Role != "fixer" || atts[0].N != 1 || atts[0].Status != "ok" ||
		atts[1].Role != "fixer" || atts[1].Status != AttemptRunning {
		t.Fatalf("Attempts = %+v; want the two fixer rows", atts)
	}
	running, err := s.RunningAttempts(ctx)
	if err != nil {
		t.Fatalf("RunningAttempts with a fixer row: %v", err)
	}
	if len(running) != 1 || running[0].Role != "fixer" || running[0].N != 2 {
		t.Fatalf("RunningAttempts = %+v; want the running fixer row", running)
	}
	if _, _, err := s.GoalStats(ctx); err != nil {
		t.Fatalf("GoalStats with a fixer row: %v", err)
	}
}
