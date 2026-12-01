package store

import (
	"context"
	"testing"
)

// liveClaimRunning makes task id running under a claim of pid, with one running attempt.
func liveClaimRunning(t *testing.T, s *Store, id string, pid int) int64 {
	t.Helper()
	ctx := context.Background()
	if err := s.ClaimTasks(ctx, Claimer{Owner: id + "-owner", PID: pid, Command: "keep"}, []string{id}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, id, TaskRunning, PhaseImplement, ""); err != nil {
		t.Fatal(err)
	}
	a, err := s.StartAttempt(ctx, id, 1, "implementer")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestLiveClaimKeepsTaskRunningThroughRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// pid 100 is alive, pid 200 is dead.
	s := claimStore(t, map[int]bool{200: true}, "alive", "dead", "free")
	liveClaimRunning(t, s, "alive", 100)
	liveClaimRunning(t, s, "dead", 200)

	recoverable, err := s.RecoverableAttempts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(recoverable) != 1 || recoverable[0].TaskID != "dead" {
		t.Errorf("RecoverableAttempts = %+v; want only the attempt of dead", recoverable)
	}

	tasks, attempts, err := s.RecoverInterrupted(ctx, nil)
	if err != nil || tasks != 1 || attempts != 1 {
		t.Fatalf("RecoverInterrupted = %d, %d, %v; want 1, 1, nil", tasks, attempts, err)
	}
	for id, want := range map[string]string{"alive": TaskRunning, "dead": TaskPending, "free": TaskPending} {
		got, err := s.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != want {
			t.Errorf("%s status = %s; want %s", id, got.Status, want)
		}
	}
	for id, want := range map[string]string{"alive": AttemptRunning, "dead": AttemptAbandoned} {
		atts, err := s.Attempts(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if len(atts) != 1 || atts[0].Status != want {
			t.Errorf("%s attempts = %+v; want one %s", id, atts, want)
		}
	}
	var recovered []string
	rows, err := s.DB().QueryContext(ctx, `SELECT task_id FROM events WHERE kind = 'task-recovered' ORDER BY task_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		recovered = append(recovered, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(recovered) != 1 || recovered[0] != "dead" {
		t.Errorf("task-recovered events for %v; want [dead]", recovered)
	}
	claims, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := claims["alive"]; !ok || len(claims) != 1 {
		t.Errorf("claims after recovery = %+v; want only alive's", claims)
	}
	var n int
	if err := s.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM task_claims WHERE task_id = 'dead'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("dead claim still stored")
	}
}
