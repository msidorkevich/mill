package store

import (
	"context"
	"encoding/json"
	"testing"
)

// unblockGoalSetup makes goal g with tasks ids, puts each task in the status blocked gives it
// (pending otherwise), and sets the goal blocked.
func unblockGoalSetup(t *testing.T, s *Store, ids []string, statuses map[string]string) {
	t.Helper()
	holdsGoalTasks(t, s, ids, nil)
	for id, st := range statuses {
		storeSeedStatus(t, s, id, st)
	}
	if err := s.SetGoalStatus(context.Background(), "g", GoalBlocked, "a task is blocked"); err != nil {
		t.Fatal(err)
	}
}

func unblockGoalWant(t *testing.T, s *Store, status string) {
	t.Helper()
	g, err := s.GetGoal(context.Background(), "g")
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != status {
		t.Fatalf("goal = %s %q, want %s", g.Status, g.Reason, status)
	}
	if status != GoalBlocked && g.Reason != "" {
		t.Fatalf("goal reason = %q, want empty", g.Reason)
	}
	if status == GoalBlocked {
		return
	}
	var data string
	if err := s.DB().QueryRow(`SELECT data FROM events WHERE kind = 'goal-status' AND goal_id = 'g' ORDER BY seq DESC LIMIT 1`).
		Scan(&data); err != nil {
		t.Fatalf("read the last goal-status event: %v", err)
	}
	var ev map[string]string
	if err := json.Unmarshal([]byte(data), &ev); err != nil {
		t.Fatal(err)
	}
	if ev["status"] != status || ev["reason"] != "" {
		t.Fatalf("last goal-status event = %v, want %s with no reason", ev, status)
	}
}

func TestGoalUnblockWhenBlockedTaskLandsMerged(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	unblockGoalSetup(t, s, []string{"a", "b"}, map[string]string{"g/a": TaskBlocked})
	if err := s.LandMerged(context.Background(), "g/a", "merged"); err != nil {
		t.Fatal(err)
	}
	unblockGoalWant(t, s, GoalApproved)
}

func TestGoalUnblockWhenBlockedTaskLandsEmpty(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	unblockGoalSetup(t, s, []string{"a", "b"}, map[string]string{"g/a": TaskBlocked})
	// An empty landing records landed through SetTaskStatus.
	if err := s.SetTaskStatus(context.Background(), "g/a", TaskLanded, "", ""); err != nil {
		t.Fatal(err)
	}
	unblockGoalWant(t, s, GoalApproved)
}

func TestGoalUnblockWhenBlockedTaskIsRetried(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	unblockGoalSetup(t, s, []string{"a"}, map[string]string{"g/a": TaskBlocked})
	if err := s.RetryTask(context.Background(), "g/a"); err != nil {
		t.Fatal(err)
	}
	unblockGoalWant(t, s, GoalApproved)
}

func TestGoalUnblockWhenPublishBlockedTaskIsClearedToVerified(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	unblockGoalSetup(t, s, []string{"a", "b"}, map[string]string{"g/a": TaskVerified})
	approve(t, s, "g/a", 1)
	if err := s.BlockPublish(ctx, "g/a", 0, "push refused"); err != nil {
		t.Fatal(err)
	}
	c := BlockClear{Kind: ClearTaskLands, Ref: "g/b", Free: true}
	retryClearSet(t, s, "g/a", c)
	if !retryClearRun(t, s, "g/a", c) {
		t.Fatal("RetryClearedBlock = false, want true")
	}
	if got := spbTask(t, s, "g/a"); got.Status != TaskVerified {
		t.Fatalf("task = %s, want verified", got.Status)
	}
	unblockGoalWant(t, s, GoalApproved)
}

func TestGoalUnblockKeepsGoalBlockedWhileAnotherTaskIsBlocked(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	unblockGoalSetup(t, s, []string{"a", "b"}, map[string]string{"g/a": TaskBlocked, "g/b": TaskBlocked})
	if err := s.SetTaskStatus(context.Background(), "g/a", TaskLanded, "", ""); err != nil {
		t.Fatal(err)
	}
	unblockGoalWant(t, s, GoalBlocked)
	if err := s.RetryTask(context.Background(), "g/b"); err != nil {
		t.Fatal(err)
	}
	unblockGoalWant(t, s, GoalApproved)
}

func TestGoalUnblockKeepsGoalBlockedWhenOneOfTwoBlockedTasksIsRetried(t *testing.T) {
	t.Parallel()
	for name, retry := range map[string]func(s *Store) error{
		"RetryTask": func(s *Store) error { return s.RetryTask(context.Background(), "g/a") },
		"RetryTasks": func(s *Store) error {
			got, err := s.RetryTasks(context.Background(), []string{"g/a"}, "retry")
			if err == nil && len(got) != 1 {
				t.Errorf("RetryTasks retried %v, want [g/a]", got)
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			unblockGoalSetup(t, s, []string{"a", "b"}, map[string]string{"g/a": TaskBlocked, "g/b": TaskBlocked})
			if err := retry(s); err != nil {
				t.Fatal(err)
			}
			if got := spbTask(t, s, "g/a"); got.Status != TaskPending {
				t.Fatalf("task = %s, want pending", got.Status)
			}
			unblockGoalWant(t, s, GoalBlocked)
		})
	}
}

func TestGoalUnblockKeepsGoalBlockedWhenOneOfTwoBlockedTasksIsCleared(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	unblockGoalSetup(t, s, []string{"a", "b", "c"}, map[string]string{"g/a": TaskVerified, "g/b": TaskBlocked})
	approve(t, s, "g/a", 1)
	if err := s.BlockPublish(ctx, "g/a", 0, "push refused"); err != nil {
		t.Fatal(err)
	}
	c := BlockClear{Kind: ClearTaskLands, Ref: "g/c", Free: true}
	retryClearSet(t, s, "g/a", c)
	if !retryClearRun(t, s, "g/a", c) {
		t.Fatal("RetryClearedBlock = false, want true")
	}
	if got := spbTask(t, s, "g/a"); got.Status != TaskVerified {
		t.Fatalf("task = %s, want verified", got.Status)
	}
	unblockGoalWant(t, s, GoalBlocked)
}

func TestGoalUnblockMakesGoalDoneWhenEveryTaskIsSettled(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	unblockGoalSetup(t, s, []string{"a", "b"}, map[string]string{"g/a": TaskBlocked, "g/b": TaskVerified})
	if err := s.SetTaskStatus(context.Background(), "g/a", TaskVerified, "", ""); err != nil {
		t.Fatal(err)
	}
	unblockGoalWant(t, s, GoalDone)
}
