package store

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
)

// startMarkedTask creates task t1 and starts its first implementer attempt.
func startMarkedTask(t *testing.T, s *Store) int64 {
	t.Helper()
	ctx := context.Background()
	if err := s.CreateTask(ctx, spec("t1")); err != nil {
		t.Fatal(err)
	}
	id, err := s.StartAttempt(ctx, "t1", 1, RoleImplementer)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func runningMarker(t *testing.T, s *Store) string {
	t.Helper()
	got, err := s.RunningAttempts(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("RunningAttempts = %+v, %v; want one attempt", got, err)
	}
	return got[0].Marker
}

func TestAttemptMarkerIsReturnedByRunningAttempts(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	id := startMarkedTask(t, s)
	if err := s.SetAttemptMarker(context.Background(), id, "mark-1"); err != nil {
		t.Fatal(err)
	}
	if got := runningMarker(t, s); got != "mark-1" {
		t.Fatalf("Marker = %q, want mark-1", got)
	}
}

func TestAttemptMarkerIsRefusedForFinishedOrUnknownAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	id := startMarkedTask(t, s)
	if err := s.FinishAttempt(ctx, id, "ok", budget.Usage{}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []int64{id, id + 100} {
		err := s.SetAttemptMarker(ctx, bad, "mark-1")
		if want := fmt.Sprintf("attempt %d:", bad); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("SetAttemptMarker(%d) = %v, want error naming %q", bad, err, want)
		}
	}
	got, err := s.Attempts(ctx, "t1")
	if err != nil || len(got) != 1 || got[0].Marker != "" {
		t.Fatalf("Attempts = %+v, %v; want one attempt without a marker", got, err)
	}
}

func TestAttemptMarkerIsClearedWhenTheRowIsReused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	id := startMarkedTask(t, s)
	if err := s.SetAttemptMarker(ctx, id, "mark-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartAttempt(ctx, "t1", 1, RoleImplementer); err != nil {
		t.Fatal(err)
	}
	if got := runningMarker(t, s); got != "" {
		t.Fatalf("Marker = %q after reuse, want empty", got)
	}
}

func TestAttemptMarkerIsEmptyOnRowsOfAMigratedDatabase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	// Schema 16 is the last one without the marker column.
	old, err := openWith(ctx, path, migrations[:16])
	if err != nil {
		t.Fatal(err)
	}
	startMarkedTask(t, old)
	_, oldMinReader := readMinReader(t, old)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	s := open(t, path)
	if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, LatestVersion)
	}
	if got := runningMarker(t, s); got != "" {
		t.Fatalf("Marker = %q on an old row, want empty", got)
	}
	if _, minReader := readMinReader(t, s); minReader != blockStateMinReaderAfter(oldMinReader) {
		t.Fatalf("min_reader = %d, want %d (unchanged)", minReader, blockStateMinReaderAfter(oldMinReader))
	}
}

func TestAttemptMarkerIsNotEncodedInJSON(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(Attempt{Marker: "secret-mark"})
	if err != nil {
		t.Fatal(err)
	}
	if s := strings.ToLower(string(b)); strings.Contains(s, "marker") || strings.Contains(s, "secret-mark") {
		t.Fatalf("JSON includes the marker: %s", b)
	}
}
