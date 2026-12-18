package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/taskspec"
)

// evqFixture is two repositories sharing one store file, each with an approved goal and an
// ad-hoc task, followed by one appended event of each sort.
type evqFixture struct {
	a, b, all    *Store
	goalA, goalB string
	// mark is the last seq of the setup; the seqs below follow it in field order.
	mark                                             int64
	onGoalA, onTaskA, onAdHocA, onGoalB, onTaskB, no int64
}

func evqSetup(t *testing.T) evqFixture {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	f := evqFixture{
		a:   repoScopeOpen(t, path, repoScopeA, nil),
		b:   repoScopeOpen(t, path, repoScopeB, nil),
		all: repoScopeOpen(t, path, Repo{}, nil),
	}
	for _, r := range []struct {
		s     *Store
		adHoc string
		goal  *string
	}{{f.a, "a-adhoc", &f.goalA}, {f.b, "b-adhoc", &f.goalB}} {
		g, err := r.s.CreateGoal(ctx, "goal", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.s.ApproveGoal(ctx, g.ID, goalPlan()); err != nil {
			t.Fatal(err)
		}
		*r.goal = g.ID
		if err := r.s.CreateTask(ctx, taskspec.Spec{ID: r.adHoc, Title: r.adHoc, Kind: "implement", Spec: "s", Size: "S"}); err != nil {
			t.Fatal(err)
		}
	}
	before := evqSeqs(t, f.all, EventQuery{All: true})
	if len(before) > 0 {
		f.mark = before[len(before)-1]
	}
	f.onGoalA = evqAppend(t, f.a, f.goalA, "")
	f.onTaskA = evqAppend(t, f.a, "", f.goalA+"/a")
	f.onAdHocA = evqAppend(t, f.a, "", "a-adhoc")
	f.onGoalB = evqAppend(t, f.b, f.goalB, "")
	f.onTaskB = evqAppend(t, f.b, "", f.goalB+"/a")
	f.no = evqAppend(t, f.a, "", "")
	return f
}

func evqAppend(t *testing.T, s *Store, goalID, taskID string) int64 {
	t.Helper()
	seq, err := s.AppendEvent(context.Background(), "attempt-findings", goalID, taskID, nil)
	if err != nil {
		t.Fatal(err)
	}
	return seq
}

func evqSeqs(t *testing.T, s *Store, q EventQuery) []int64 {
	t.Helper()
	events, err := s.QueryEvents(context.Background(), q)
	if err != nil {
		t.Fatalf("QueryEvents(%+v): %v", q, err)
	}
	var seqs []int64
	for _, e := range events {
		seqs = append(seqs, e.Seq)
	}
	return seqs
}

func evqWant(t *testing.T, s *Store, q EventQuery, want ...int64) {
	t.Helper()
	if got := evqSeqs(t, s, q); !reflect.DeepEqual(got, want) {
		t.Errorf("QueryEvents(%+v) of repository %q = %v, want %v", q, s.repo.Root, got, want)
	}
}

func TestQueryEventsListsOnlyTheCurrentRepository(t *testing.T) {
	t.Parallel()
	f := evqSetup(t)
	every := []int64{f.onGoalA, f.onTaskA, f.onAdHocA, f.onGoalB, f.onTaskB, f.no}

	evqWant(t, f.a, EventQuery{After: f.mark}, f.onGoalA, f.onTaskA, f.onAdHocA)
	evqWant(t, f.b, EventQuery{After: f.mark}, f.onGoalB, f.onTaskB)
	evqWant(t, f.a, EventQuery{After: f.mark, All: true}, every...)
	evqWant(t, f.b, EventQuery{After: f.mark, All: true}, every...)
	evqWant(t, f.all, EventQuery{After: f.mark}, every...)
}

func TestQueryEventsContinuesAfterSequence(t *testing.T) {
	t.Parallel()
	f := evqSetup(t)

	evqWant(t, f.a, EventQuery{After: f.onGoalA}, f.onTaskA, f.onAdHocA)
	evqWant(t, f.a, EventQuery{After: f.mark, Limit: 2}, f.onGoalA, f.onTaskA)
	evqWant(t, f.a, EventQuery{After: f.onTaskA, Limit: 2}, f.onAdHocA)
	evqWant(t, f.a, EventQuery{After: f.mark, Limit: -1}, f.onGoalA, f.onTaskA, f.onAdHocA)
	evqWant(t, f.all, EventQuery{After: f.no})
}

func TestQueryEventsFiltersByGoalIncludingItsTasks(t *testing.T) {
	t.Parallel()
	f := evqSetup(t)

	evqWant(t, f.a, EventQuery{After: f.mark, GoalID: f.goalA}, f.onGoalA, f.onTaskA)
	evqWant(t, f.a, EventQuery{After: f.mark, GoalID: f.goalB})
	evqWant(t, f.a, EventQuery{After: f.mark, GoalID: f.goalB, All: true}, f.onGoalB, f.onTaskB)
}

func TestQueryEventsFiltersByTask(t *testing.T) {
	t.Parallel()
	f := evqSetup(t)

	evqWant(t, f.a, EventQuery{After: f.mark, TaskID: f.goalA + "/a"}, f.onTaskA)
	evqWant(t, f.a, EventQuery{After: f.mark, TaskID: f.goalB + "/a"})
	evqWant(t, f.a, EventQuery{After: f.mark, TaskID: f.goalB + "/a", All: true}, f.onTaskB)
}

func TestQueryEventsReadsWhileAnotherStoreHoldsTheWriteLock(t *testing.T) {
	t.Parallel()
	f := evqSetup(t)
	// No limit of its own: a query that needed the write lock would wait out busy_timeout
	// and fail with SQLITE_BUSY, and a write would show in total_changes.
	ctx := context.Background()
	tx, err := f.b.db.BeginTx(ctx, nil) // immediate: takes the write lock
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var before, after int
	if err := f.a.db.QueryRowContext(ctx, "SELECT total_changes()").Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := f.a.QueryEvents(ctx, EventQuery{GoalID: f.goalA}); err != nil {
		t.Fatalf("QueryEvents under another store's write lock: %v", err)
	}
	if err := f.a.db.QueryRowContext(ctx, "SELECT total_changes()").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Errorf("QueryEvents changed %d rows, want 0", after-before)
	}
}
