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

// restackWaitTask creates task id and moves it to status.
func restackWaitTask(t *testing.T, s *Store, id, status string) {
	t.Helper()
	if err := s.CreateTask(context.Background(), spec(id)); err != nil {
		t.Fatal(err)
	}
	storeSeedStatus(t, s, id, status)
}

func restackWaitOf(t *testing.T, s *Store, id string) string {
	t.Helper()
	got, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return got.RestackWait
}

func TestRestackWaitStoredAndReturnedByGetTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	for _, status := range []string{TaskPending, TaskVerified, TaskPublished} {
		id := "t-" + status
		restackWaitTask(t, s, id, status)
		if got := restackWaitOf(t, s, id); got != "" {
			t.Fatalf("%s: RestackWait = %q before any was set", id, got)
		}
		if err := s.SetRestackWait(ctx, id, "waits for g/a to move"); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if got := restackWaitOf(t, s, id); got != "waits for g/a to move" {
			t.Errorf("%s: RestackWait = %q, want the reason", id, got)
		}
	}
}

func TestRestackWaitClearedByClearRestackWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	restackWaitTask(t, s, "t", TaskVerified)
	if err := s.SetRestackWait(ctx, "t", "waits"); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearRestackWait(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	if got := restackWaitOf(t, s, "t"); got != "" {
		t.Errorf("RestackWait = %q after ClearRestackWait", got)
	}
	var null bool
	if err := s.DB().QueryRow(`SELECT restack_wait IS NULL FROM tasks WHERE id = 't'`).Scan(&null); err != nil {
		t.Fatal(err)
	}
	if !null {
		t.Error("restack_wait is not NULL after ClearRestackWait")
	}
	// Clearing a task that does not wait is no error.
	if err := s.ClearRestackWait(ctx, "t"); err != nil {
		t.Errorf("second ClearRestackWait: %v", err)
	}
}

func TestRestackWaitClearedByStatusChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	restackWaitTask(t, s, "t", TaskVerified)
	if err := s.SetRestackWait(ctx, "t", "waits"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, "t", TaskPublished, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := restackWaitOf(t, s, "t"); got != "" {
		t.Errorf("RestackWait = %q after SetTaskStatus", got)
	}
}

func TestRestackWaitClearedByBlockRestack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	restackWaitTask(t, s, "t", TaskVerified)
	if err := s.SetRestackWait(ctx, "t", "waits"); err != nil {
		t.Fatal(err)
	}
	if err := s.BlockRestack(ctx, "t", TaskVerified, "restack conflicted"); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetTask(ctx, "t")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != TaskBlocked || got.RestackWait != "" {
		t.Errorf("task = %s, RestackWait %q; want blocked without a restack wait", got.Status, got.RestackWait)
	}
}

func TestRestackWaitClearedByRecordedRestack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	restackWaitTask(t, s, "t", TaskVerified)
	restackWaitTask(t, s, "other", TaskVerified)
	for _, id := range []string{"t", "other"} {
		if err := s.SetRestackWait(ctx, id, "waits"); err != nil {
			t.Fatal(err)
		}
	}
	seq, err := s.AppendEvent(ctx, "task-restacked", "", "t", TaskRestackedData{Onto: "main", OntoSHA: "abc"})
	if err != nil {
		t.Fatal(err)
	}
	if seq == 0 {
		t.Error("AppendEvent returned seq 0 for task-restacked")
	}
	if got := restackWaitOf(t, s, "t"); got != "" {
		t.Errorf("t: RestackWait = %q after its restack was recorded", got)
	}
	if got := restackWaitOf(t, s, "other"); got != "waits" {
		t.Errorf("other: RestackWait = %q, want it kept", got)
	}
	var kind string
	if err := s.DB().QueryRow(`SELECT kind FROM events WHERE seq = ?`, seq).Scan(&kind); err != nil {
		t.Fatal(err)
	}
	if kind != "task-restacked" {
		t.Errorf("event %d kind = %q", seq, kind)
	}
}

func TestRestackWaitRefusedForFinishedOrBlockedTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	for _, status := range []string{TaskLanded, TaskDropped, TaskBlocked} {
		id := "t-" + status
		restackWaitTask(t, s, id, status)
		before, err := s.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		err = s.SetRestackWait(ctx, id, "waits")
		if err == nil {
			t.Fatalf("%s: SetRestackWait succeeded on a %s task", id, status)
		}
		if !strings.Contains(err.Error(), status) || !strings.Contains(err.Error(), "nothing was changed") {
			t.Errorf("%s: error %q does not name the status %s and that nothing changed", id, err, status)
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

func TestRestackWaitRefusesEmptyReasonAndUnknownTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	restackWaitTask(t, s, "t", TaskVerified)
	if err := s.SetRestackWait(ctx, "t", ""); err == nil || !strings.Contains(err.Error(), "ClearRestackWait") {
		t.Errorf("empty reason: err = %v, want it to point at ClearRestackWait", err)
	}
	if err := s.SetRestackWait(ctx, "missing", "waits"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("unknown task: err = %v, want not found", err)
	}
}

func TestRestackWaitMigrationKeepsRowsAndReopens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	want := reflect.ValueOf(addRestackWaitColumn).Pointer()
	i := -1
	for j, m := range migrations[:LatestVersion] {
		if m.Backfill != nil && reflect.ValueOf(m.Backfill).Pointer() == want {
			i = j
		}
	}
	if i < 0 {
		t.Fatal("no migration adds tasks.restack_wait")
	}
	if !migrations[i].Additive {
		t.Fatalf("migration %d (restack_wait) is not additive", i+1)
	}
	old, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if err := old.CreateTask(ctx, spec(id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	for round := 0; round < 2; round++ {
		s, err := Open(ctx, path, Options{Now: func() time.Time { return fixed }})
		if err != nil {
			t.Fatalf("open %d: %v", round+1, err)
		}
		for _, id := range []string{"a", "b"} {
			got, err := s.GetTask(ctx, id)
			if err != nil {
				t.Fatalf("open %d: task %s lost: %v", round+1, id, err)
			}
			if got.Status != TaskPending || (round == 0 || id == "b") && got.RestackWait != "" {
				t.Errorf("open %d: %s = %s, RestackWait %q", round+1, id, got.Status, got.RestackWait)
			}
		}
		if round == 0 {
			if err := s.SetRestackWait(ctx, "a", "waits"); err != nil {
				t.Fatal(err)
			}
		} else if got := restackWaitOf(t, s, "a"); got != "waits" {
			t.Errorf("open 2: RestackWait = %q, want it kept", got)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// A database set back to before the migration that keeps the column migrates again.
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
