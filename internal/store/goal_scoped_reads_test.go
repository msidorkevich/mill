package store

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
)

// subsetByGoal keeps the entries of m whose task id belongs to one of goals.
func subsetByGoal[V any](m map[string]V, goals ...string) map[string]V {
	out := map[string]V{}
	for id, v := range m {
		g, _ := SplitTaskID(id)
		for _, want := range goals {
			if g == want {
				out[id] = v
			}
		}
	}
	return out
}

func TestGoalScopedTaskDepsEqualUnscopedForRequestedGoals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, goals, _ := bulkSeed(t, func() time.Time { return fixed })
	all, err := s.AllTaskDeps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range [][]string{{goals[0]}, {goals[1]}, {goals[0], goals[1]}, {goals[2]}} {
		got, err := s.GoalTaskDeps(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if want := subsetByGoal(all, req...); !reflect.DeepEqual(got, want) {
			t.Errorf("deps of %v = %v, want %v", req, got, want)
		}
	}
	got, _ := s.GoalTaskDeps(ctx, []string{goals[0]})
	if len(got) != 2 {
		t.Errorf("deps of first goal = %v, want 2 tasks with deps", got)
	}
}

func TestGoalScopedAttemptStatsEqualUnscopedForRequestedGoals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, goals, _ := bulkSeed(t, func() time.Time { return fixed })
	all, err := s.TaskAttemptStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range [][]string{{goals[0]}, {goals[1]}, {goals[0], goals[1]}, {goals[2]}} {
		got, err := s.GoalAttemptStats(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if want := subsetByGoal(all, req...); !reflect.DeepEqual(got, want) {
			t.Errorf("attempt stats of %v = %v, want %v", req, got, want)
		}
	}
	got, _ := s.GoalAttemptStats(ctx, []string{goals[1]})
	if len(got) != 1 || got[TaskID(goals[1], "a")].MaxN != 1 {
		t.Errorf("attempt stats of second goal = %+v", got)
	}
}

func TestGoalScopedUsagesEqualUnscopedForRequestedGoals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, goals, _ := bulkSeed(t, func() time.Time { return fixed })
	all, err := s.GoalUsages(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range [][]string{{goals[0]}, {goals[1]}, {goals[0], goals[1]}, {goals[2]}} {
		got, err := s.UsagesOfGoals(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]budget.Usage{}
		for _, g := range req {
			if u, ok := all[g]; ok {
				want[g] = u
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("usages of %v = %v, want %v", req, got, want)
		}
	}
}

func TestGoalScopedReadsOfEmptyGoalSetRunNoQuery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _, _ := bulkSeed(t, func() time.Time { return fixed })
	// A closed store fails every query, so success proves none ran.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, goals := range [][]string{nil, {}} {
		deps, err := s.GoalTaskDeps(ctx, goals)
		if err != nil || deps == nil || len(deps) != 0 {
			t.Errorf("GoalTaskDeps(%v) = %v, %v", goals, deps, err)
		}
		stats, err := s.GoalAttemptStats(ctx, goals)
		if err != nil || stats == nil || len(stats) != 0 {
			t.Errorf("GoalAttemptStats(%v) = %v, %v", goals, stats, err)
		}
		us, err := s.UsagesOfGoals(ctx, goals)
		if err != nil || us == nil || len(us) != 0 {
			t.Errorf("UsagesOfGoals(%v) = %v, %v", goals, us, err)
		}
	}
	if _, err := s.GoalTaskDeps(ctx, []string{"x"}); err == nil || !strings.Contains(err.Error(), "goal task deps") {
		t.Errorf("non-empty read on a closed store should fail, got %v", err)
	}
}
