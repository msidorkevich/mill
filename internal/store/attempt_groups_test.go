package store

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func wantGroups(t *testing.T, s *Store, id int64, pgids []int, since time.Time) {
	t.Helper()
	got, gotSince, err := s.AttemptGroups(context.Background(), id)
	if err != nil {
		t.Fatalf("AttemptGroups(%d): %v", id, err)
	}
	if !slices.Equal(got, pgids) || !gotSince.Equal(since) || gotSince.IsZero() != since.IsZero() {
		t.Fatalf("AttemptGroups(%d) = %v, %v; want %v, %v", id, got, gotSince, pgids, since)
	}
}

func addGroup(t *testing.T, s *Store, id int64, pgid int, since time.Time) {
	t.Helper()
	if err := s.AddAttemptGroup(context.Background(), id, pgid, since); err != nil {
		t.Fatal(err)
	}
}

func TestAttemptGroupsAreReadBackForARunningAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	s := open(t, path)
	id := startMarkedTask(t, s)
	other, err := s.StartAttempt(ctx, "t1", 1, "verifier")
	if err != nil {
		t.Fatal(err)
	}
	addGroup(t, s, id, 300, fixed.Add(time.Minute))
	addGroup(t, s, id, 100, fixed)
	addGroup(t, s, other, 200, fixed.Add(time.Hour))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// As crash recovery does: a new process opens the database.
	s2 := open(t, path)
	running, err := s2.RunningAttempts(ctx)
	if err != nil || len(running) != 2 || running[0].ID != id {
		t.Fatalf("RunningAttempts = %+v, %v; want attempts %d and %d", running, err, id, other)
	}
	wantGroups(t, s2, id, []int{100, 300}, fixed)
	wantGroups(t, s2, other, []int{200}, fixed.Add(time.Hour))
}

func TestAttemptGroupAddedTwiceIsANoOp(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	id := startMarkedTask(t, s)
	addGroup(t, s, id, 100, fixed)
	addGroup(t, s, id, 100, fixed.Add(-time.Hour))
	addGroup(t, s, id, 100, fixed.Add(time.Hour))
	wantGroups(t, s, id, []int{100}, fixed)
}

func TestAttemptGroupsAreEmptyForAnAttemptWithoutGroups(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	id := startMarkedTask(t, s)
	wantGroups(t, s, id, nil, time.Time{})
}

func TestAttemptGroupIsRefusedForAnUnknownAttempt(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	if err := s.AddAttemptGroup(context.Background(), 99, 100, fixed); err == nil {
		t.Fatal("AddAttemptGroup on an unknown attempt succeeded")
	}
	wantGroups(t, s, 99, nil, time.Time{})
}

func TestAttemptGroupsAreClearedWhenTheRowIsReused(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	id := startMarkedTask(t, s)
	addGroup(t, s, id, 100, fixed)
	if _, err := s.StartAttempt(context.Background(), "t1", 1, RoleImplementer); err != nil {
		t.Fatal(err)
	}
	wantGroups(t, s, id, nil, time.Time{})
}

func TestAttemptGroupsMigrationKeepsExistingRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	// Schema 17 is the last one without the attempt_groups table.
	old, err := openWith(ctx, path, migrations[:17])
	if err != nil {
		t.Fatal(err)
	}
	if err := old.CreateTask(ctx, spec("t1")); err != nil {
		t.Fatal(err)
	}
	// StartAttempt of this build only touches attempt_groups when it reuses a row.
	id, err := old.StartAttempt(ctx, "t1", 1, RoleImplementer)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.SetAttemptMarker(ctx, id, "mark-1"); err != nil {
		t.Fatal(err)
	}
	_, oldMinReader := readMinReader(t, old)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	s := open(t, path)
	if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, LatestVersion)
	}
	if _, err := s.GetTask(ctx, "t1"); err != nil {
		t.Fatalf("GetTask after migration: %v", err)
	}
	if got := runningMarker(t, s); got != "mark-1" {
		t.Fatalf("Marker = %q after migration, want mark-1", got)
	}
	if _, minReader := readMinReader(t, s); minReader != blockStateMinReaderAfter(oldMinReader) {
		t.Fatalf("min_reader = %d, want %d (unchanged)", minReader, blockStateMinReaderAfter(oldMinReader))
	}
	wantGroups(t, s, id, nil, time.Time{})
	addGroup(t, s, id, 100, fixed)
	wantGroups(t, s, id, []int{100}, fixed)
}
