package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// bulkSeed approves three goals (a <- b <- c plus d, with a different shape in each) and
// records attempts on some tasks only. It returns the store, the goal ids and every task id.
func bulkSeed(t *testing.T, now func() time.Time) (*Store, []string, []string) {
	t.Helper()
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "mill.db"), Options{Now: now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	var goals, tasks []string
	for i := 0; i < 3; i++ {
		a, b, c, d := spec("a"), spec("b"), spec("c"), spec("d")
		a.DependsOn = []string{}
		b.DependsOn = []string{"a"}
		c.DependsOn = []string{"b", "a"}
		d.DependsOn = []string{}
		ts := []taskspec.Spec{a, b, c, d}
		if i == 2 {
			ts = ts[:1] // a goal with a single task and no deps
		}
		g, err := s.CreateGoal(ctx, "goal", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ApproveGoal(ctx, g.ID, plan.Plan{Goal: "g", Assumptions: []string{}, Tasks: ts}); err != nil {
			t.Fatal(err)
		}
		goals = append(goals, g.ID)
		for _, sp := range ts {
			tasks = append(tasks, TaskID(g.ID, sp.ID))
		}
	}
	// Attempts: goal 0 tasks a (two attempts) and b; goal 1 task a; goal 2 none.
	record := func(task string, n int, role string, in int64, cost float64) {
		id, err := s.StartAttempt(ctx, task, n, role)
		if err != nil {
			t.Fatal(err)
		}
		u := budget.Usage{InputTokens: in, OutputTokens: in * 2, CacheWriteTokens: in + 1, CacheReadTokens: in + 2, CostUSD: cost}
		if err := s.FinishAttempt(ctx, id, "ok", u, false, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	record(TaskID(goals[0], "a"), 1, "implementer", 10, 0.25)
	record(TaskID(goals[0], "a"), 2, "implementer", 20, 0.5)
	record(TaskID(goals[0], "a"), 2, "verifier", 5, 0.125)
	record(TaskID(goals[0], "b"), 1, "implementer", 7, 1)
	record(TaskID(goals[1], "a"), 1, "implementer", 3, 0.75)
	return s, goals, tasks
}

func TestBulkTaskDepsMatchPerTaskDeps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _, tasks := bulkSeed(t, func() time.Time { return fixed })
	all, err := s.AllTaskDeps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	withDeps := 0
	for _, id := range tasks {
		want, err := s.TaskDeps(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := all[id]
		if len(want) == 0 {
			if ok {
				t.Errorf("task %s without deps present: %v", id, got)
			}
			continue
		}
		withDeps++
		if !reflect.DeepEqual(got, want) {
			t.Errorf("deps of %s = %v, want %v", id, got, want)
		}
	}
	if withDeps != 4 || len(all) != withDeps {
		t.Errorf("tasks with deps = %d, map size = %d, want 4", withDeps, len(all))
	}
	c := TaskID(goalOf(tasks[0]), "c")
	if want := []string{TaskID(goalOf(tasks[0]), "b"), TaskID(goalOf(tasks[0]), "a")}; !reflect.DeepEqual(all[c], want) {
		t.Errorf("deps of %s = %v, want plan order %v", c, all[c], want)
	}
}

func TestBulkAttemptStatsMatchPerTaskReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _, tasks := bulkSeed(t, func() time.Time { return fixed })
	all, err := s.TaskAttemptStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	with := 0
	for _, id := range tasks {
		n, err := s.MaxAttemptN(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		u, err := s.TaskUsage(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		cpu, err := s.TaskCPUTime(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := all[id]
		if n == 0 {
			if ok {
				t.Errorf("task %s without attempts present: %+v", id, got)
			}
			continue
		}
		with++
		if want := (TaskAttemptStat{MaxN: n, Usage: u, CPU: cpu}); got != want {
			t.Errorf("stat of %s = %+v, want %+v", id, got, want)
		}
	}
	if with != 3 || len(all) != with {
		t.Errorf("tasks with attempts = %d, map size = %d, want 3", with, len(all))
	}
}

func TestBulkGoalUsagesMatchGoalUsage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, goals, _ := bulkSeed(t, func() time.Time { return fixed })
	all, err := s.GoalUsages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range goals {
		want, err := s.GoalUsage(ctx, g)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := all[g]
		if want == (budget.Usage{}) {
			if ok {
				t.Errorf("goal %s without attempts present: %+v", g, got)
			}
			continue
		}
		if got != want {
			t.Errorf("usage of %s = %+v, want %+v", g, got, want)
		}
	}
	if len(all) != 2 {
		t.Errorf("map size = %d, want 2", len(all))
	}
}

func TestBulkGoalTaskStampMovesOnTaskChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clock := fixed
	s, goals, _ := bulkSeed(t, func() time.Time { return clock })
	before, err := s.GoalTaskStamps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i, g := range goals {
		n, err := s.GoalTasks(ctx, g)
		if err != nil {
			t.Fatal(err)
		}
		if before[g].Tasks != len(n) {
			t.Errorf("goal %d: tasks = %d, want %d", i, before[g].Tasks, len(n))
		}
	}
	clock = clock.Add(time.Minute)
	if err := s.SetTaskStatus(ctx, TaskID(goals[0], "b"), TaskBlocked, "", "stuck"); err != nil {
		t.Fatal(err)
	}
	after, err := s.GoalTaskStamps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if after[goals[0]] == before[goals[0]] {
		t.Errorf("stamp of the changed goal did not move: %+v", after[goals[0]])
	}
	for _, g := range goals[1:] {
		if after[g] != before[g] {
			t.Errorf("stamp of untouched goal %s moved: %+v -> %+v", g, before[g], after[g])
		}
	}
}

func goalOf(taskID string) string {
	g, _ := SplitTaskID(taskID)
	return g
}
