package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestKeeperWatchStepIsStoredAndListed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tkwOpen(t, "", nil)
	id := tkwStart(t, s, 10, "/repo", "g1", fixed)
	if w := tkwByID(t, s)[id]; w.Step != "" || w.WaitsOn != "" || !w.StepSince.IsZero() {
		t.Fatalf("new watch step = %q, %q, %v; want none", w.Step, w.WaitsOn, w.StepSince)
	}
	at := fixed.Add(time.Minute)
	if err := s.SetKeeperWatchStep(ctx, id, "gate", "task t1", at); err != nil {
		t.Fatal(err)
	}
	w := tkwByID(t, s)[id]
	if w.Step != "gate" || w.WaitsOn != "task t1" || !w.StepSince.Equal(at) {
		t.Fatalf("step = %q, %q, %v; want gate, task t1, %v", w.Step, w.WaitsOn, w.StepSince, at)
	}
}

func TestKeeperWatchStepIsClearedWhenThePassEnds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tkwOpen(t, "", nil)
	id := tkwStart(t, s, 10, "/repo", "g1", fixed)
	if err := s.SetKeeperWatchStep(ctx, id, "gate", "task t1", fixed); err != nil {
		t.Fatal(err)
	}
	if err := s.KeeperPassEnded(ctx, id, fixed.Add(time.Minute), nil, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if w := tkwByID(t, s)[id]; w.Step != "" || w.WaitsOn != "" || !w.StepSince.IsZero() {
		t.Fatalf("step after pass end = %q, %q, %v; want none", w.Step, w.WaitsOn, w.StepSince)
	}
}

func TestKeeperWatchStepIsClearedWhenTheWatchStops(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tkwOpen(t, "", nil)
	id := tkwStart(t, s, 10, "/repo", "g1", fixed)
	if err := s.SetKeeperWatchStep(ctx, id, "ci", "checks", fixed); err != nil {
		t.Fatal(err)
	}
	if err := s.StopKeeperWatch(ctx, id, fixed.Add(time.Minute), "done"); err != nil {
		t.Fatal(err)
	}
	if w := tkwByID(t, s)[id]; w.Step != "" || w.WaitsOn != "" || !w.StepSince.IsZero() {
		t.Fatalf("step after stop = %q, %q, %v; want none", w.Step, w.WaitsOn, w.StepSince)
	}
}

func TestKeeperWatchStepOfAnUnknownWatchNamesIt(t *testing.T) {
	t.Parallel()
	s := tkwOpen(t, "", nil)
	err := s.SetKeeperWatchStep(context.Background(), 4242, "gate", "", fixed)
	if err == nil || !strings.Contains(err.Error(), "4242") {
		t.Fatalf("error = %v; want one naming watch 4242", err)
	}
}

func TestKeeperWatchStepMigratesExistingDatabasesWithEmptySteps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	n := -1
	for i, m := range migrations {
		if strings.Contains(m.SQL, "step_since") {
			n = i
		}
	}
	if n < 0 || !migrations[n].Additive {
		t.Fatalf("no additive migration adds the step columns (found at index %d)", n)
	}
	old, err := openWith(ctx, path, migrations[:n])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.db.ExecContext(ctx, `INSERT INTO keeper_watches (repo_root, goal_id, owner, pid, started_at)
		VALUES ('/repo', 'g1', 'owner-10', 10, ?)`, watchTime(fixed)); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s := open(t, path)
	ws, err := s.KeeperWatches(ctx)
	if err != nil || len(ws) != 1 {
		t.Fatalf("watches = %+v, %v; want 1", ws, err)
	}
	if w := ws[0]; w.Step != "" || w.WaitsOn != "" || !w.StepSince.IsZero() {
		t.Fatalf("migrated step = %q, %q, %v; want none", w.Step, w.WaitsOn, w.StepSince)
	}
}
