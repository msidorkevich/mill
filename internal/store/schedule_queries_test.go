package store

import (
	"context"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
)

func TestScheduleCandidatesQueryCountIsIndependentOfGoalCount(t *testing.T) {
	t.Parallel()
	counts := map[int]int64{}
	for _, n := range []int{2, 8} {
		s := newStore(t)
		schedSeedWaitingGoals(t, s, n)
		queries := schedCountQueries(t, s)
		sch, err := s.ScheduleCandidates(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		counts[n] = queries.Load()
		if len(sch.Goals) != n || len(sch.Tasks) != 3*n {
			t.Fatalf("with %d waiting goals: schedule has %d goals and %d tasks, want %d and %d",
				n, len(sch.Goals), len(sch.Tasks), n, 3*n)
		}
		schedAssertMatchesPerGoal(t, s, sch)
	}
	if counts[2] == 0 || counts[2] != counts[8] {
		t.Fatalf("ScheduleCandidates did %d queries for 2 goals and %d for 8, want the same nonzero number",
			counts[2], counts[8])
	}
}

func TestScheduleCandidatesMatchesPerGoalReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	schedSeedWaitingGoals(t, s, 2)
	// A draft goal, a done goal with every task settled and a done goal with a pending task.
	if _, err := s.CreateGoal(ctx, "draft", nil); err != nil {
		t.Fatal(err)
	}
	settled := schedSeedGoal(t, s, "settled", TaskPublished)
	if err := s.SetGoalStatus(ctx, settled, GoalDone, ""); err != nil {
		t.Fatal(err)
	}
	open := schedSeedGoal(t, s, "open", "")
	if err := s.SetGoalStatus(ctx, open, GoalDone, ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"s1", "s2", "s3"} {
		if err := s.CreateTask(ctx, spec(id)); err != nil {
			t.Fatal(err)
		}
	}
	storeSeedStatus(t, s, "s2", TaskVerified)
	schedSeedWaitingGoals(t, s, 1)

	sch, err := s.ScheduleCandidates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range sch.Goals {
		if g.ID == settled {
			t.Fatalf("schedule lists done goal %s whose tasks are all settled", settled)
		}
	}
	if last := sch.Tasks[len(sch.Tasks)-1].ID; last != "s3" {
		t.Fatalf("last scheduled task = %s, want the pending single task s3", last)
	}
	schedAssertMatchesPerGoal(t, s, sch)
}

// schedCountQueries registers s so that ScheduleCandidates counts its queries, and returns the
// counter.
func schedCountQueries(t *testing.T, s *Store) *atomic.Int64 {
	t.Helper()
	c := new(atomic.Int64)
	scheduleQueries.Store(s, c)
	t.Cleanup(func() { scheduleQueries.Delete(s) })
	return c
}

// schedSeedGoal creates an approved goal with the three-task plan and sets each of its tasks to
// status (” leaves them pending). It returns the goal's id.
func schedSeedGoal(t *testing.T, s *Store, title, status string) string {
	t.Helper()
	ctx := context.Background()
	g, err := s.CreateGoal(ctx, title, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, goalPlan()); err != nil {
		t.Fatal(err)
	}
	if status != "" {
		for _, local := range []string{"a", "b", "c"} {
			storeSeedStatus(t, s, TaskID(g.ID, local), status)
		}
	}
	return g.ID
}

// schedSeedWaitingGoals creates n running goals whose tasks are all published and wait for
// their merges.
func schedSeedWaitingGoals(t *testing.T, s *Store, n int) {
	t.Helper()
	for i := range n {
		id := schedSeedGoal(t, s, fmt.Sprintf("waiting %d", i), TaskPublished)
		if err := s.SetGoalStatus(context.Background(), id, GoalRunning, ""); err != nil {
			t.Fatal(err)
		}
	}
}

// schedAssertMatchesPerGoal fails unless sch equals the schedule built from ListGoals, GoalTasks,
// GetTask and TaskDeps one goal and one task at a time.
func schedAssertMatchesPerGoal(t *testing.T, s *Store, sch Schedule) {
	t.Helper()
	ctx := context.Background()
	goals, err := s.ListGoals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := Schedule{Deps: map[string][]string{}}
	for _, g := range goals {
		switch g.Status {
		case GoalApproved, GoalRunning, GoalBlocked, GoalDone:
		default:
			continue
		}
		tasks, err := s.GoalTasks(ctx, g.ID)
		if err != nil {
			t.Fatal(err)
		}
		if g.Status == GoalDone {
			unfinished := false
			for _, tk := range tasks {
				if !Done(tk.Status) && tk.Status != TaskDropped {
					unfinished = true
				}
			}
			if !unfinished {
				continue
			}
		}
		want.Goals = append(want.Goals, g)
		want.Tasks = append(want.Tasks, tasks...)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM tasks WHERE (goal_id IS NULL OR goal_id = '') AND status = ?
		ORDER BY rowid`, TaskPending)
	if err != nil {
		t.Fatal(err)
	}
	var single []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		single = append(single, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	for _, id := range single {
		tk, err := s.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		want.Tasks = append(want.Tasks, tk)
	}
	for _, tk := range want.Tasks {
		deps, err := s.TaskDeps(ctx, tk.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(deps) > 0 {
			want.Deps[tk.ID] = deps
		}
	}
	if !reflect.DeepEqual(sch, want) {
		t.Fatalf("ScheduleCandidates = %+v\nwant (per-goal reads) %+v", sch, want)
	}
}
