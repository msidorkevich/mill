package store

import (
	"context"
	"encoding/json"
	"testing"
)

// retryGoalSetup creates goal g with task g/a, the goal in goalStatus with goalReason and the
// task in taskStatus.
func retryGoalSetup(t *testing.T, goalStatus, goalReason, taskStatus string) *Store {
	t.Helper()
	s := holdsStore(t, &liveSet{})
	holdsGoalTasks(t, s, []string{"a"}, nil)
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, `UPDATE goals SET status = ?, reason = ? WHERE id = 'g'`, goalStatus, goalReason); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE tasks SET status = ? WHERE id = 'g/a'`, taskStatus); err != nil {
		t.Fatal(err)
	}
	return s
}

// retryGoalStatusEvents returns the statuses of the goal-status events of goal g.
func retryGoalStatusEvents(t *testing.T, s *Store) []string {
	t.Helper()
	evs, err := s.Events(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		if e.Kind != "goal-status" || e.GoalID != "g" {
			continue
		}
		var d GoalStatusData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d.Status)
	}
	return out
}

func retryGoalGet(t *testing.T, s *Store) Goal {
	t.Helper()
	g, err := s.GetGoal(context.Background(), "g")
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestRetryTaskApprovesBlockedGoal(t *testing.T) {
	s := retryGoalSetup(t, GoalBlocked, "task g/a is blocked: gate failed", TaskBlocked)
	if err := s.RetryTask(context.Background(), "g/a"); err != nil {
		t.Fatal(err)
	}
	g := retryGoalGet(t, s)
	if g.Status != GoalApproved || g.Reason != "" {
		t.Errorf("goal = %s %q, want approved with no reason", g.Status, g.Reason)
	}
	if got := retryGoalStatusEvents(t, s); len(got) != 1 || got[0] != GoalApproved {
		t.Errorf("goal-status events = %v, want [approved]", got)
	}
	if st := holdsGet(t, s, "g/a").status; st != TaskPending {
		t.Errorf("task status = %s, want pending", st)
	}
}

func TestRetryTasksApprovesBlockedGoal(t *testing.T) {
	s := retryGoalSetup(t, GoalBlocked, "task g/a failed", TaskFailed)
	ids, err := s.RetryTasks(context.Background(), []string{"g/a"}, "retried")
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 {
		t.Fatalf("retried = %v, want [g/a]", ids)
	}
	if g := retryGoalGet(t, s); g.Status != GoalApproved || g.Reason != "" {
		t.Errorf("goal = %s %q, want approved with no reason", g.Status, g.Reason)
	}
	if got := retryGoalStatusEvents(t, s); len(got) != 1 || got[0] != GoalApproved {
		t.Errorf("goal-status events = %v, want [approved]", got)
	}
}

func TestRetryTaskKeepsGoalInOtherStatus(t *testing.T) {
	for _, status := range []string{GoalRunning, GoalApproved} {
		t.Run(status, func(t *testing.T) {
			s := retryGoalSetup(t, status, "some reason", TaskBlocked)
			if err := s.RetryTask(context.Background(), "g/a"); err != nil {
				t.Fatal(err)
			}
			if g := retryGoalGet(t, s); g.Status != status || g.Reason != "some reason" {
				t.Errorf("goal = %s %q, want %s %q", g.Status, g.Reason, status, "some reason")
			}
			if got := retryGoalStatusEvents(t, s); len(got) != 0 {
				t.Errorf("goal-status events = %v, want none", got)
			}
		})
	}
}

func TestRetryTaskRefusedKeepsGoalBlocked(t *testing.T) {
	s := retryGoalSetup(t, GoalBlocked, "task g/a is blocked", TaskVerified)
	if err := s.RetryTask(context.Background(), "g/a"); err == nil {
		t.Fatal("RetryTask of a verified task succeeded, want refused")
	}
	if g := retryGoalGet(t, s); g.Status != GoalBlocked || g.Reason != "task g/a is blocked" {
		t.Errorf("goal = %s %q, want blocked with its reason", g.Status, g.Reason)
	}
	if got := retryGoalStatusEvents(t, s); len(got) != 0 {
		t.Errorf("goal-status events = %v, want none", got)
	}
}
