package store

import (
	"context"
	"testing"
)

func dropGoalState(t *testing.T, s *Store, id string) (status, reason string) {
	t.Helper()
	g, err := s.GetGoal(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return g.Status, g.Reason
}

func dropGoalSet(t *testing.T, s *Store, g string, letters map[string]string) {
	t.Helper()
	for l, st := range letters {
		if _, err := s.db.ExecContext(context.Background(), `UPDATE tasks SET status = ?, reason = 'stuck' WHERE id = ?`, st, TaskID(g, l)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDropOfEveryTaskDropsTheGoalWithReason(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := depsGoal(t, s)
	for _, l := range []string{"c", "b", "a", "d"} {
		if st, _ := dropGoalState(t, s, g); st == GoalDropped {
			t.Fatalf("goal dropped before task %s was dropped", l)
		}
		if err := s.DropTask(ctx, TaskID(g, l), "reason "+l); err != nil {
			t.Fatal(err)
		}
	}
	st, r := dropGoalState(t, s, g)
	want := "every task was dropped: " + TaskID(g, "a") + ": reason a; " + TaskID(g, "b") + ": reason b; " +
		TaskID(g, "c") + ": reason c; " + TaskID(g, "d") + ": reason d"
	if st != GoalDropped || r != want {
		t.Fatalf("goal = %s %q, want dropped %q", st, r, want)
	}
	if !GoalClosed(GoalDropped) || !GoalClosed(GoalLanded) || GoalClosed(GoalDone) {
		t.Fatal("GoalClosed must be true only for landed and dropped")
	}
}

func TestDropOfLastBlockedTaskMakesBlockedGoalDone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := depsGoal(t, s)
	dropGoalSet(t, s, g, map[string]string{"a": TaskVerified, "b": TaskVerified, "c": TaskVerified, "d": TaskBlocked})
	if err := s.SetGoalStatus(ctx, g, GoalBlocked, "d is blocked"); err != nil {
		t.Fatal(err)
	}
	if err := s.DropTask(ctx, TaskID(g, "d"), "not needed"); err != nil {
		t.Fatal(err)
	}
	if st, r := dropGoalState(t, s, g); st != GoalDone || r != "" {
		t.Fatalf("goal = %s %q, want done with no reason", st, r)
	}
}

func TestDropOfBlockedTaskWithPendingTasksMakesBlockedGoalApproved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := depsGoal(t, s)
	dropGoalSet(t, s, g, map[string]string{"d": TaskBlocked})
	if err := s.SetGoalStatus(ctx, g, GoalBlocked, "d is blocked"); err != nil {
		t.Fatal(err)
	}
	if err := s.DropTask(ctx, TaskID(g, "d"), "not needed"); err != nil {
		t.Fatal(err)
	}
	if st, r := dropGoalState(t, s, g); st != GoalApproved || r != "" {
		t.Fatalf("goal = %s %q, want approved with no reason", st, r)
	}
}

func TestDropLeavesGoalAloneWhileAnotherTaskIsBlocked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := depsGoal(t, s)
	dropGoalSet(t, s, g, map[string]string{"c": TaskBlocked, "d": TaskBlocked})
	if err := s.SetGoalStatus(ctx, g, GoalBlocked, "blocked"); err != nil {
		t.Fatal(err)
	}
	if err := s.DropTask(ctx, TaskID(g, "d"), "not needed"); err != nil {
		t.Fatal(err)
	}
	if st, r := dropGoalState(t, s, g); st != GoalBlocked || r != "blocked" {
		t.Fatalf("goal = %s %q, want blocked unchanged", st, r)
	}
}

func TestFailedDropLeavesGoalUnchanged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := depsGoal(t, s)
	dropGoalSet(t, s, g, map[string]string{"a": TaskBlocked})
	if err := s.SetGoalStatus(ctx, g, GoalBlocked, "a is blocked"); err != nil {
		t.Fatal(err)
	}
	if err := s.DropTask(ctx, TaskID(g, "a"), "x"); err == nil {
		t.Fatal("DropTask of a task with open dependents succeeded")
	}
	if st, r := dropGoalState(t, s, g); st != GoalBlocked || r != "a is blocked" {
		t.Fatalf("goal = %s %q, want blocked unchanged", st, r)
	}
	if st, _ := taskStatus(t, s, TaskID(g, "a")); st != TaskBlocked {
		t.Fatalf("task status = %s, want blocked", st)
	}
}
