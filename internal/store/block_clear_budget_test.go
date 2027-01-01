package store

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// sbcMigrationIndex is the index of the migration that gives budget blocks their kind.
func sbcMigrationIndex(t *testing.T) int {
	t.Helper()
	for i, m := range migrations {
		if strings.Contains(m.SQL, "clear_kind = 'budget'") {
			return i
		}
	}
	t.Fatal("no migration records the budget clear kind")
	return -1
}

func TestBudgetClearIsNotListedForAutomaticClearing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "mill.db"))
	for id, c := range map[string]BlockClear{
		"budget": {Kind: ClearBudget, Ref: "budget"},
		"slept":  {Kind: ClearSlept},
	} {
		if err := s.CreateTask(ctx, spec(id)); err != nil {
			t.Fatal(err)
		}
		storeSeedStatus(t, s, id, TaskBlocked)
		if err := s.SetBlockClear(ctx, id, c); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.BlockedWithClear(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if ids := blockClearIDs(got); !slices.Equal(ids, []string{"slept"}) {
		t.Errorf("BlockedWithClear = %v, want [slept]", ids)
	}
}

func TestBudgetClearMigrationRecordsOlderBudgetBlocks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	i := sbcMigrationIndex(t)
	if !migrations[i].Additive {
		t.Fatalf("migration %d is not additive", i+1)
	}
	old, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatal(err)
	}
	goal, err := old.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	const (
		taskReason = "the gate failed; task budget cannot cover another attempt: spent $0.90 of $1.00"
		goalReason = "goal budget exhausted for " // followed by the goal id
	)
	rows := []struct {
		id, status, reason, kind, ref string
		wantKind, wantRef             string
	}{
		{"task-none", TaskBlocked, taskReason, "", "", ClearBudget, "task-none"},
		{"task-op", TaskBlocked, taskReason, ClearOperator, "", ClearBudget, "task-op"},
		{"goal-none", TaskBlocked, goalReason + goal.ID, "", "", ClearBudget, goal.ID},
		{"goal-op", TaskBlocked, goalReason + goal.ID, ClearOperator, "", ClearBudget, goal.ID},
		{"other-op", TaskBlocked, "the gate failed", ClearOperator, "", ClearOperator, ""},
		{"other-none", TaskBlocked, "the gate failed", "", "", "", ""},
		{"other-kind", TaskBlocked, taskReason, ClearGoalLands, "g9", ClearGoalLands, "g9"},
		{"not-blocked", TaskPending, taskReason, "", "", "", ""},
	}
	for _, r := range rows {
		if err := old.CreateTask(ctx, spec(r.id)); err != nil {
			t.Fatal(err)
		}
		if _, err := old.DB().Exec(`UPDATE tasks SET goal_id = ?, status = ?, reason = ?, clear_kind = ?, clear_ref = ? WHERE id = ?`,
			goal.ID, r.status, r.reason, r.kind, r.ref, r.id); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	s := open(t, path)
	for _, r := range rows {
		var kind, ref string
		if err := s.DB().QueryRow(`SELECT clear_kind, clear_ref FROM tasks WHERE id = ?`, r.id).Scan(&kind, &ref); err != nil {
			t.Fatal(err)
		}
		if kind != r.wantKind || ref != r.wantRef {
			t.Errorf("%s: clear = %q %q, want %q %q", r.id, kind, ref, r.wantKind, r.wantRef)
		}
	}
}
