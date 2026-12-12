package store

import (
	"context"
	"testing"
)

// failEventInsert makes every insert of an event of kind fail, as a full disk or a broken
// events table would.
func failEventInsert(t *testing.T, s *Store, kind string) {
	t.Helper()
	if _, err := s.DB().ExecContext(context.Background(), `CREATE TRIGGER fail_event_insert
		BEFORE INSERT ON events WHEN NEW.kind = '`+kind+`'
		BEGIN SELECT RAISE(ABORT, 'injected event failure'); END`); err != nil {
		t.Fatal(err)
	}
}

func TestCreateTaskIsAtomicWithItsEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	failEventInsert(t, s, "task-created")
	if err := s.CreateTask(ctx, spec("t1")); err == nil {
		t.Fatal("CreateTask succeeded although its event insert failed")
	}
	var n int
	if err := s.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE id = 't1'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("tasks rows for t1 = %d after a failed event insert; want 0", n)
	}
}

func TestUpdateTaskSpecIsAtomicWithItsEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	if err := s.CreateTask(ctx, spec("t1")); err != nil {
		t.Fatal(err)
	}
	failEventInsert(t, s, "task-spec-updated")
	edited := spec("t1")
	edited.Title, edited.Spec = "edited title", "edited spec"
	if err := s.UpdateTaskSpec(ctx, edited); err == nil {
		t.Fatal("UpdateTaskSpec succeeded although its event insert failed")
	}
	got, err := s.GetTask(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "Title t1" || got.Spec.Spec != "do it" {
		t.Fatalf("task after a failed event insert = title %q spec %q; want the original", got.Title, got.Spec.Spec)
	}
}

func TestMarkTaskCleanedIsAtomicWithItsEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	if err := s.CreateTask(ctx, spec("t1")); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveBranch(ctx, Branch{TaskID: "t1", Name: "mill/t1", Base: "main", BaseSHA: "b1", Worktree: "/tmp/wt-t1"}); err != nil {
		t.Fatal(err)
	}
	failEventInsert(t, s, "task-cleaned")
	if err := s.MarkTaskCleaned(ctx, "t1", map[string]string{"worktree": "/tmp/wt-t1"}); err == nil {
		t.Fatal("MarkTaskCleaned succeeded although its event insert failed")
	}
	var wt string
	if err := s.DB().QueryRowContext(ctx, `SELECT worktree FROM branches WHERE task_id = 't1'`).Scan(&wt); err != nil {
		t.Fatal(err)
	}
	if wt != "/tmp/wt-t1" {
		t.Fatalf("worktree after a failed event insert = %q; want /tmp/wt-t1", wt)
	}
}
