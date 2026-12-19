package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// bulkReadStore counts the deps, attempt and usage calls of the bulk and the per-item reads.
type bulkReadStore struct {
	*store.Store
	allDeps, stats, usages, stamps  int
	taskDeps, maxAttempt, taskUsage int
	goalUsage                       int
}

func (s *bulkReadStore) GoalTaskDeps(ctx context.Context, ids []string) (map[string][]string, error) {
	s.allDeps++
	return s.Store.GoalTaskDeps(ctx, ids)
}

func (s *bulkReadStore) GoalAttemptStats(ctx context.Context, ids []string) (map[string]store.TaskAttemptStat, error) {
	s.stats++
	return s.Store.GoalAttemptStats(ctx, ids)
}

func (s *bulkReadStore) UsagesOfGoals(ctx context.Context, ids []string) (map[string]budget.Usage, error) {
	s.usages++
	return s.Store.UsagesOfGoals(ctx, ids)
}

func (s *bulkReadStore) GoalTaskStamps(ctx context.Context) (map[string]store.GoalTaskStamp, error) {
	s.stamps++
	return s.Store.GoalTaskStamps(ctx)
}

func (s *bulkReadStore) TaskDeps(ctx context.Context, id string) ([]string, error) {
	s.taskDeps++
	return s.Store.TaskDeps(ctx, id)
}

func (s *bulkReadStore) MaxAttemptN(ctx context.Context, id string) (int, error) {
	s.maxAttempt++
	return s.Store.MaxAttemptN(ctx, id)
}

func (s *bulkReadStore) TaskUsage(ctx context.Context, id string) (budget.Usage, error) {
	s.taskUsage++
	return s.Store.TaskUsage(ctx, id)
}

func (s *bulkReadStore) GoalUsage(ctx context.Context, id string) (budget.Usage, error) {
	s.goalUsage++
	return s.Store.GoalUsage(ctx, id)
}

// bulkReadOpen opens an empty store in a temp dir.
func bulkReadOpen(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// bulkReadSeed approves one goal per entry of sizes, each with that many tasks t0..tN, all
// but t0 depending on t0. It returns the goal ids.
func bulkReadSeed(t *testing.T, s *store.Store, sizes ...int) []string {
	t.Helper()
	ctx := context.Background()
	var ids []string
	for gi, n := range sizes {
		title := fmt.Sprintf("Goal %d", gi)
		g, err := s.CreateGoal(ctx, title, nil)
		if err != nil {
			t.Fatal(err)
		}
		var specs []taskspec.Spec
		for i := range n {
			if i == 0 {
				specs = append(specs, spec("t0"))
			} else {
				specs = append(specs, spec(fmt.Sprintf("t%d", i), "t0"))
			}
		}
		if err := s.ApproveGoal(ctx, g.ID, plan.Plan{Goal: title, Tasks: specs}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, g.ID)
	}
	return ids
}

// bulkReadFull settles one full read of s in a new model.
func bulkReadFull(t *testing.T, s Store) *Model {
	t.Helper()
	m := New(Options{Store: s, Now: func() time.Time { return clock }})
	asyncTick(m, clock)
	return m
}

func TestBulkReadQueriesDoNotGrowWithTasks(t *testing.T) {
	t.Parallel()
	for _, sz := range [][]int{{2, 1}, {5, 5, 5, 5, 5, 5}} {
		s := bulkReadOpen(t)
		bulkReadSeed(t, s, sz...)
		cs := &bulkReadStore{Store: s}
		bulkReadFull(t, cs)
		if cs.allDeps != 1 || cs.stats != 1 || cs.usages != 1 {
			t.Errorf("%d goals: GoalTaskDeps/GoalAttemptStats/UsagesOfGoals calls = %d/%d/%d, want 1/1/1",
				len(sz), cs.allDeps, cs.stats, cs.usages)
		}
		if cs.taskDeps != 0 || cs.maxAttempt != 0 || cs.taskUsage != 0 || cs.goalUsage != 0 {
			t.Errorf("%d goals: per-item calls TaskDeps/MaxAttemptN/TaskUsage/GoalUsage = %d/%d/%d/%d, want 0",
				len(sz), cs.taskDeps, cs.maxAttempt, cs.taskUsage, cs.goalUsage)
		}
	}
}

func TestBulkReadShowsSameCostsAndAttempts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := bulkReadOpen(t)
	gids := bulkReadSeed(t, s, 3, 2)
	// t1 of the first goal: two attempts; t2: one; the second goal's t0: one.
	for _, a := range []struct {
		task string
		n    int
		cost float64
	}{{gids[0] + "/t1", 1, 0.5}, {gids[0] + "/t1", 2, 1.25}, {gids[0] + "/t2", 1, 0.75}, {gids[1] + "/t0", 1, 2}} {
		id, err := s.StartAttempt(ctx, a.task, a.n, "implementer")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FinishAttempt(ctx, id, "ok", budget.Usage{CostUSD: a.cost}, false, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	m := bulkReadFull(t, s)

	// The snapshot equals what the per-item reads return.
	for _, g := range m.snap.Goals {
		u, err := s.GoalUsage(ctx, g.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got := m.snap.Spend[g.ID]; got != u.CostUSD {
			t.Errorf("spend of %s = %v, want %v", g.ID, got, u.CostUSD)
		}
		for _, gt := range m.snap.Tasks[g.ID] {
			deps, err := s.TaskDeps(ctx, gt.ID)
			if err != nil {
				t.Fatal(err)
			}
			n, err := s.MaxAttemptN(ctx, gt.ID)
			if err != nil {
				t.Fatal(err)
			}
			tu, err := s.TaskUsage(ctx, gt.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(append([]string(nil), gt.Deps...), append([]string(nil), deps...)) || gt.Attempt != n || gt.Cost != tu.CostUSD {
				t.Errorf("%s: deps %v attempt %d cost %v, want %v %d %v", gt.ID, gt.Deps, gt.Attempt, gt.Cost, deps, n, tu.CostUSD)
			}
		}
	}

	// And the panes show them: goals are newest first, so the second goal is selected first.
	if got := screen(m); !strings.Contains(got, "$2.00") || !strings.Contains(got, "$2.50") {
		t.Errorf("goals pane lacks the spends $2.00 and $2.50:\n%s", got)
	}
	press(m, "down", "tab")
	got := screen(m)
	for _, want := range []string{"#2   $1.75", "#1   $0.75", "-    $0.00"} {
		if !strings.Contains(got, want) {
			t.Errorf("tasks pane lacks %q:\n%s", want, got)
		}
	}
}
