package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
)

func TestTaskScopeFilesAreSortedAndDeduplicated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	if err := s.AddTaskScopeFiles(ctx, "t1", "mergecheck", []string{"b.go", "a.go", "b.go"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.TaskScopeFiles(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a.go", "b.go"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("TaskScopeFiles = %v, want %v", got, want)
	}
}

func TestTaskScopeFilesAddingTwiceKeepsOneRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	for _, src := range []string{"one", "two"} {
		if err := s.AddTaskScopeFiles(ctx, "t1", src, []string{"a.go"}); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM task_scope_files`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows = %d, %v; want 1", n, err)
	}
	got, _ := s.TaskScopeFiles(ctx, "t1")
	if !reflect.DeepEqual(got, []string{"a.go"}) {
		t.Fatalf("TaskScopeFiles = %v, want [a.go]", got)
	}
}

func TestTaskScopeFilesOfOtherTasksAreNotReturned(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	if err := s.AddTaskScopeFiles(ctx, "t1", "x", []string{"a.go"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddTaskScopeFiles(ctx, "t2", "x", []string{"b.go"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.TaskScopeFiles(ctx, "t1")
	if err != nil || !reflect.DeepEqual(got, []string{"a.go"}) {
		t.Fatalf("TaskScopeFiles(t1) = %v, %v; want [a.go]", got, err)
	}
	if got, err := s.TaskScopeFiles(ctx, "none"); err != nil || len(got) != 0 {
		t.Fatalf("TaskScopeFiles(none) = %v, %v; want none", got, err)
	}
}

func TestTaskScopeFilesMigrationKeepsExistingData(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	old, err := openWith(ctx, path, migrations[:LatestVersion-1])
	if err != nil {
		t.Fatal(err)
	}
	if err := old.CreateTask(ctx, spec("t1")); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	s := open(t, path)
	if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, LatestVersion)
	}
	if _, err := s.GetTask(ctx, "t1"); err != nil {
		t.Fatalf("task lost by the migration: %v", err)
	}
	if err := s.AddTaskScopeFiles(ctx, "t1", "x", []string{"a.go"}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.TaskScopeFiles(ctx, "t1"); err != nil || !reflect.DeepEqual(got, []string{"a.go"}) {
		t.Fatalf("TaskScopeFiles = %v, %v; want [a.go]", got, err)
	}
}
