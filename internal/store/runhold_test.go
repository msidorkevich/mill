package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunHoldSetIsReadBackAndClearRemovesIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	since := time.Date(2026, 3, 1, 10, 0, 0, 123456789, time.FixedZone("x", 3600))
	want := RunHold{Kind: RunHoldUnreachable, What: "api.anthropic.com", Since: since, PID: 4242}
	if err := s.SetRunHold(ctx, "/repo/a", want); err != nil {
		t.Fatalf("SetRunHold: %v", err)
	}
	got, ok, err := s.RunHold(ctx, "/repo/a")
	if err != nil || !ok {
		t.Fatalf("RunHold = %+v, %v, %v; want the hold", got, ok, err)
	}
	if got.Kind != want.Kind || got.What != want.What || !got.Since.Equal(want.Since) || got.PID != want.PID {
		t.Errorf("RunHold = %+v, want %+v", got, want)
	}

	// Setting again replaces the hold.
	later := RunHold{Kind: RunHoldUnreachable, What: "codex", Since: since.Add(time.Hour), PID: 7}
	if err := s.SetRunHold(ctx, "/repo/a", later); err != nil {
		t.Fatalf("SetRunHold again: %v", err)
	}
	if got, ok, err := s.RunHold(ctx, "/repo/a"); err != nil || !ok || got.What != "codex" || got.PID != 7 || !got.Since.Equal(later.Since) {
		t.Errorf("RunHold after a second set = %+v, %v, %v; want %+v", got, ok, err, later)
	}

	if err := s.ClearRunHold(ctx, "/repo/a"); err != nil {
		t.Fatalf("ClearRunHold: %v", err)
	}
	if got, ok, err := s.RunHold(ctx, "/repo/a"); err != nil || ok {
		t.Errorf("RunHold after clear = %+v, %v, %v; want none", got, ok, err)
	}
	if err := s.ClearRunHold(ctx, "/repo/a"); err != nil {
		t.Errorf("ClearRunHold without a hold: %v; want no error", err)
	}
}

func TestRunHoldOfOneRepositoryIsNotSeenFromAnother(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	if err := s.SetRunHold(ctx, "/repo/a", RunHold{Kind: RunHoldUnreachable, What: "claude", Since: fixed, PID: 1}); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := s.RunHold(ctx, "/repo/b"); err != nil || ok {
		t.Errorf("RunHold(/repo/b) = %+v, %v, %v; want none", got, ok, err)
	}
	if err := s.ClearRunHold(ctx, "/repo/b"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.RunHold(ctx, "/repo/a"); err != nil || !ok {
		t.Errorf("RunHold(/repo/a) after clearing /repo/b = %v, %v; want the hold kept", ok, err)
	}
}

func TestRunHoldRejectsUnknownKindAndEmptyRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	if err := s.SetRunHold(ctx, "/repo/a", RunHold{Kind: "paused", Since: fixed}); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Errorf("SetRunHold(paused) error = %v, want one naming the kind", err)
	}
	if err := s.SetRunHold(ctx, "", RunHold{Kind: RunHoldUnreachable, Since: fixed}); err == nil {
		t.Error("SetRunHold with an empty root succeeded, want an error")
	}
	if _, ok, err := s.RunHold(ctx, "/repo/a"); err != nil || ok {
		t.Errorf("RunHold after rejected sets = %v, %v; want none", ok, err)
	}
}

func TestRunHoldMigrationKeepsExistingRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	i := -1
	for n, m := range migrations[:LatestVersion] {
		if strings.Contains(m.SQL, "CREATE TABLE IF NOT EXISTS run_holds ") {
			i = n
		}
	}
	if i < 0 || !migrations[i].Additive {
		t.Fatalf("no additive migration creates run_holds (found at index %d)", i)
	}
	old, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatal(err)
	}
	g, err := old.CreateGoal(ctx, "before", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.RecordMergeCheck(ctx, "/repo/a", fixed); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s := open(t, path)
	if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("schema version = %d, %v; want %d", v, err, LatestVersion)
	}
	if _, err := s.GetGoal(ctx, g.ID); err != nil {
		t.Errorf("goal %s lost by the migration: %v", g.ID, err)
	}
	if at, ok, err := s.LastMergeCheck(ctx, "/repo/a"); err != nil || !ok || !at.Equal(fixed) {
		t.Errorf("LastMergeCheck after migration = %v, %v, %v; want %v", at, ok, err, fixed)
	}
	if _, ok, err := s.RunHold(ctx, "/repo/a"); err != nil || ok {
		t.Errorf("RunHold after migration = %v, %v; want none", ok, err)
	}
	if err := s.SetRunHold(ctx, "/repo/a", RunHold{Kind: RunHoldUnreachable, What: "claude", Since: fixed, PID: 3}); err != nil {
		t.Errorf("SetRunHold after migration: %v", err)
	}
}

func TestRunHoldAcceptsHostKind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	want := RunHold{Kind: RunHoldHost, What: "herdr: server not running", Since: fixed, PID: 9}
	if err := s.SetRunHold(ctx, "/repo/a", want); err != nil {
		t.Fatalf("SetRunHold(host): %v", err)
	}
	got, ok, err := s.RunHold(ctx, "/repo/a")
	if err != nil || !ok || got.Kind != RunHoldHost || got.What != want.What || got.PID != want.PID || !got.Since.Equal(want.Since) {
		t.Errorf("RunHold = %+v, %v, %v; want %+v", got, ok, err, want)
	}
}
