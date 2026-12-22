package store

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// blockClearMigrationIndex is the index in migrations of the migration that adds the
// clear_* columns of tasks.
func blockClearMigrationIndex(t *testing.T) int {
	t.Helper()
	want := reflect.ValueOf(addBlockClearColumns).Pointer()
	for i, m := range migrations[:LatestVersion] {
		if m.Backfill != nil && reflect.ValueOf(m.Backfill).Pointer() == want {
			return i
		}
	}
	t.Fatal("no migration adds tasks.clear_kind")
	return -1
}

// blockClearBlocked creates task id and blocks it.
func blockClearBlocked(t *testing.T, s *Store, id string) {
	t.Helper()
	if err := s.CreateTask(context.Background(), spec(id)); err != nil {
		t.Fatal(err)
	}
	storeSeedStatus(t, s, id, TaskBlocked)
}

func blockClearIDs(ts []Task) []string {
	var out []string
	for _, t := range ts {
		out = append(out, t.ID)
	}
	return out
}

func TestBlockClearMigrationAddsColumnsAndReopens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	i := blockClearMigrationIndex(t)
	if !migrations[i].Additive {
		t.Fatalf("migration %d (clear_*) is not additive", i+1)
	}
	old, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatal(err)
	}
	if err := old.CreateTask(ctx, spec("t")); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	for round := 0; round < 2; round++ {
		s, err := Open(ctx, path, Options{Now: func() time.Time { return fixed }})
		if err != nil {
			t.Fatalf("open %d: %v", round+1, err)
		}
		for _, col := range []string{"clear_kind", "clear_ref", "clear_free"} {
			var n int
			if err := s.DB().QueryRow(`SELECT count(*) FROM pragma_table_info('tasks') WHERE name = ?`, col).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 1 {
				t.Errorf("open %d: tasks column %s missing", round+1, col)
			}
		}
		got, err := s.GetTask(ctx, "t")
		if err != nil {
			t.Fatal(err)
		}
		if got.BlockClear != nil {
			t.Errorf("BlockClear = %+v on a row from before the migration, want nil", *got.BlockClear)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// A database set back to before the migration that keeps the columns migrates again.
	raw, err := openWith(ctx, path, migrations[:LatestVersion])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.DB().Exec(fmt.Sprintf(`PRAGMA user_version = %d`, i)); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path, Options{Now: func() time.Time { return fixed }})
	if err != nil {
		t.Fatalf("reopen after setting the version back: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestBlockClearStoredAndReturnedByGetTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	blockClearBlocked(t, s, "t")
	want := BlockClear{Kind: ClearTaskLands, Ref: "g/dep", Free: true}
	if err := s.SetBlockClear(ctx, "t", want); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetTask(ctx, "t")
	if err != nil {
		t.Fatal(err)
	}
	if got.BlockClear == nil || *got.BlockClear != want {
		t.Fatalf("BlockClear = %+v, want %+v", got.BlockClear, want)
	}
}

func TestBlockClearRefusedForTaskNotBlocked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	for _, status := range []string{TaskPending, TaskVerified} {
		id := "t-" + status
		if err := s.CreateTask(ctx, spec(id)); err != nil {
			t.Fatal(err)
		}
		storeSeedStatus(t, s, id, status)
		before, err := s.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		err = s.SetBlockClear(ctx, id, BlockClear{Kind: ClearReachable, Ref: "github.com"})
		if err == nil {
			t.Fatalf("%s: SetBlockClear succeeded on a %s task", id, status)
		}
		if !strings.Contains(err.Error(), status) {
			t.Errorf("%s: error %q does not name the status %s", id, err, status)
		}
		after, err := s.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(before, after) {
			t.Errorf("%s: row changed:\nbefore %+v\nafter  %+v", id, before, after)
		}
	}
}

func TestBlockClearClearedWhenTaskLeavesBlocked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	for _, status := range []string{TaskPending, TaskVerified, TaskDropped} {
		id := "t-" + status
		blockClearBlocked(t, s, id)
		if err := s.SetBlockClear(ctx, id, BlockClear{Kind: ClearHostWorks, Ref: "h", Free: true}); err != nil {
			t.Fatal(err)
		}
		storeSeedStatus(t, s, id, status)
		got, err := s.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.BlockClear != nil {
			t.Errorf("%s: BlockClear = %+v after moving to %s, want nil", id, *got.BlockClear, status)
		}
		var kind, ref string
		var free bool
		if err := s.DB().QueryRow(`SELECT clear_kind, clear_ref, clear_free FROM tasks WHERE id = ?`, id).
			Scan(&kind, &ref, &free); err != nil {
			t.Fatal(err)
		}
		if kind != "" || ref != "" || free {
			t.Errorf("%s: row keeps clear (%q, %q, %t) after moving to %s", id, kind, ref, free, status)
		}
	}
}

func TestBlockClearListsBlockedTasksOfRepoWithCondition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	a := repoColOpen(t, path, repoColA)
	b := repoColOpen(t, path, repoColB)

	blockClearBlocked(t, a, "c")
	blockClearBlocked(t, a, "a")
	blockClearBlocked(t, a, "op")
	blockClearBlocked(t, a, "none")
	blockClearBlocked(t, a, "left")
	blockClearBlocked(t, b, "other")
	for id, c := range map[string]BlockClear{
		"c":    {Kind: ClearSlept},
		"a":    {Kind: ClearGoalLands, Ref: "g"},
		"op":   {Kind: ClearOperator},
		"left": {Kind: ClearBaseMoved, Ref: "main"},
	} {
		if err := a.SetBlockClear(ctx, id, c); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.SetBlockClear(ctx, "other", BlockClear{Kind: ClearReachable, Ref: "x"}); err != nil {
		t.Fatal(err)
	}
	storeSeedStatus(t, a, "left", TaskPending)

	got, err := a.BlockedWithClear(ctx, repoColA.Root)
	if err != nil {
		t.Fatal(err)
	}
	if ids := blockClearIDs(got); !reflect.DeepEqual(ids, []string{"a", "c"}) {
		t.Fatalf("BlockedWithClear(%s) = %v, want [a c]", repoColA.Root, ids)
	}
	if got[0].BlockClear == nil || got[0].BlockClear.Kind != ClearGoalLands || got[0].BlockClear.Ref != "g" {
		t.Errorf("a: BlockClear = %+v", got[0].BlockClear)
	}
	got, err = b.BlockedWithClear(ctx, repoColB.Root)
	if err != nil {
		t.Fatal(err)
	}
	if ids := blockClearIDs(got); !reflect.DeepEqual(ids, []string{"other"}) {
		t.Fatalf("BlockedWithClear(%s) = %v, want [other]", repoColB.Root, ids)
	}
}
