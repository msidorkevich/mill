package store

import (
	"context"
	"path/filepath"
	"testing"
)

func changeTokenOf(t *testing.T, s *Store) int64 {
	t.Helper()
	tok, err := s.ChangeToken(context.Background())
	if err != nil {
		t.Fatalf("ChangeToken: %v", err)
	}
	return tok
}

func TestChangeTokenStaysWhileIdle(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	a := changeTokenOf(t, s)
	if _, err := s.ListGoals(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b := changeTokenOf(t, s); a != b {
		t.Fatalf("token moved without a write: %d -> %d", a, b)
	}
}

func TestChangeTokenMovesOnWritesOfThisProcess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	a := changeTokenOf(t, s)
	if err := s.CreateTask(ctx, spec("a")); err != nil {
		t.Fatal(err)
	}
	b := changeTokenOf(t, s)
	if a == b {
		t.Fatal("token did not move after CreateTask")
	}
	if err := s.SetTaskStatus(ctx, "a", "running", "", ""); err != nil {
		t.Fatal(err)
	}
	c := changeTokenOf(t, s)
	if c == b {
		t.Fatal("token did not move after SetTaskStatus")
	}
	if _, err := s.AppendEvent(ctx, "note", "", "a", nil); err != nil {
		t.Fatal(err)
	}
	if d := changeTokenOf(t, s); d == c {
		t.Fatal("token did not move after AppendEvent")
	}
}

func TestChangeTokenMovesOnWritesOfAnotherConnection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	reader := open(t, path)
	writer := open(t, path)
	a := changeTokenOf(t, reader)
	if err := writer.CreateTask(ctx, spec("a")); err != nil {
		t.Fatal(err)
	}
	b := changeTokenOf(t, reader)
	if a == b {
		t.Fatal("token did not move after another connection wrote a task")
	}
	if _, err := writer.DB().ExecContext(ctx, `UPDATE tasks SET status = 'failed' WHERE id = 'a'`); err != nil {
		t.Fatal(err)
	}
	if c := changeTokenOf(t, reader); c == b {
		t.Fatal("token did not move after another connection updated a task without an event")
	}
}
