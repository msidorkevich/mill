package store

import (
	"context"
	"testing"
)

// runningGoalTask creates a running goal with one task, local, and returns the goal id and
// the task's full id.
func runningGoalTask(t *testing.T, s *Store, local string) (goalID, taskID string) {
	t.Helper()
	ctx := context.Background()
	g, err := s.CreateGoal(ctx, "goal "+local, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := TaskID(g.ID, local)
	if err := s.CreateTask(ctx, spec(id)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `UPDATE tasks SET goal_id = ? WHERE id = ?`, g.ID, id); err != nil {
		t.Fatal(err)
	}
	if err := s.SetGoalStatus(ctx, g.ID, GoalRunning, ""); err != nil {
		t.Fatal(err)
	}
	return g.ID, id
}

// goalStatusEvents returns the statuses of a goal's goal-status events, in order.
func goalStatusEvents(t *testing.T, s *Store, goalID string) []string {
	t.Helper()
	rows, err := s.DB().QueryContext(context.Background(),
		`SELECT json_extract(data, '$.status') FROM events WHERE kind = 'goal-status' AND goal_id = ? ORDER BY seq`, goalID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var st string
		if err := rows.Scan(&st); err != nil {
			t.Fatal(err)
		}
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func wantGoalStatus(t *testing.T, s *Store, goalID, want string) {
	t.Helper()
	g, err := s.GetGoal(context.Background(), goalID)
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != want {
		t.Errorf("goal %s status = %s; want %s", goalID, g.Status, want)
	}
}

func TestRecoverInterruptedApprovesRunningGoalWithNothingRunning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// pid 200 is dead.
	s := claimStore(t, map[int]bool{200: true})
	killed, killedTask := runningGoalTask(t, s, "killed")
	liveClaimRunning(t, s, killedTask, 200)
	idle, _ := runningGoalTask(t, s, "idle")

	if _, _, err := s.RecoverInterrupted(ctx, nil); err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{killed, idle} {
		wantGoalStatus(t, s, g, GoalApproved)
		evs := goalStatusEvents(t, s, g)
		if len(evs) == 0 || evs[len(evs)-1] != GoalApproved {
			t.Errorf("goal %s goal-status events = %v; want the last approved", g, evs)
		}
	}
	task, err := s.GetTask(ctx, killedTask)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != TaskPending {
		t.Errorf("task %s status = %s; want pending", killedTask, task.Status)
	}
}

func TestRecoverInterruptedLeavesGoalWithLiveClaimOrRunningTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// pids 100 and 101 are alive.
	s := claimStore(t, nil)
	// A live process runs a task of the goal.
	running, runningTask := runningGoalTask(t, s, "running")
	liveClaimRunning(t, s, runningTask, 100)
	// A live process holds a claim on a goal's task that is not running.
	claimed, claimedTask := runningGoalTask(t, s, "claimed")
	if err := s.ClaimTasks(ctx, Claimer{Owner: "keep-owner", PID: 101, Command: "keep"}, []string{claimedTask}); err != nil {
		t.Fatal(err)
	}

	if _, _, err := s.RecoverInterrupted(ctx, nil); err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{running, claimed} {
		wantGoalStatus(t, s, g, GoalRunning)
		if evs := goalStatusEvents(t, s, g); len(evs) != 1 || evs[0] != GoalRunning {
			t.Errorf("goal %s goal-status events = %v; want only [running]", g, evs)
		}
	}
}
