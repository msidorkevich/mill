package store

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// mgcOldVersion is the schema version of the outdated database the tests build: a few
// migrations short of the latest, so each of them would fail if it ran twice.
var mgcOldVersion = LatestVersion - 3

// mgcOutdatedDB creates a database at schema version mgcOldVersion and returns its path.
func mgcOutdatedDB(t *testing.T, ctx context.Context) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mill.db")
	s, err := Open(ctx, path, Options{migrations: migrations[:mgcOldVersion]})
	if err != nil {
		t.Fatalf("create the outdated database: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close the outdated database: %v", err)
	}
	return path
}

// mgcBackups returns the backup files next to the database at path.
func mgcBackups(t *testing.T, path string) []string {
	t.Helper()
	got, err := filepath.Glob(filepath.Join(filepath.Dir(path), "backups", "mill-*.db"))
	if err != nil {
		t.Fatalf("list backups: %v", err)
	}
	return got
}

// mgcUserVersion reads PRAGMA user_version of the database file at path.
func mgcUserVersion(t *testing.T, ctx context.Context, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer db.Close()
	var v int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		t.Fatalf("read the schema version of %s: %v", path, err)
	}
	return v
}

// mgcOpenResult is what one concurrent Open returned.
type mgcOpenResult struct {
	store *Store
	err   error
	log   string
}

func TestTwoStoresMigrateOutdatedDatabaseOnce(t *testing.T) {
	ctx := testenv.HangContext(t)
	path := mgcOutdatedDB(t, ctx)

	arrived := make(chan struct{})
	release := make(chan struct{})
	migrateAfterVersionRead = func() {
		arrived <- struct{}{}
		<-release
	}
	t.Cleanup(func() { migrateAfterVersionRead = nil })

	// Each store gets its own clock so two backups would get two file names.
	clocks := []time.Time{
		time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC),
	}
	results := make([]mgcOpenResult, len(clocks))
	ended := make(chan struct{})
	var endOnce sync.Once
	var wg sync.WaitGroup
	for i, at := range clocks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer endOnce.Do(func() { close(ended) })
			var log bytes.Buffer
			s, err := Open(ctx, path, Options{Now: func() time.Time { return at }, Log: &log})
			results[i] = mgcOpenResult{store: s, err: err, log: log.String()}
		}()
	}
	end := testenv.End{What: "an Open returned before both stores reached the barrier", C: ended}
	for i := range clocks {
		testenv.ReceiveUntil(t, "store "+string(rune('A'+i))+" at the barrier", arrived, end)
	}
	// Both stores have read the old version; let them race for the migration.
	close(release)
	wg.Wait()

	backupLines := 0
	for i, r := range results {
		if r.err != nil {
			t.Fatalf("Open %d failed: %v", i, r.err)
		}
		t.Cleanup(func() { r.store.Close() })
		backupLines += strings.Count(r.log, "Backed up ")
		v, err := r.store.SchemaVersion(ctx)
		if err != nil {
			t.Fatalf("schema version through store %d: %v", i, err)
		}
		if v != LatestVersion {
			t.Errorf("store %d sees schema version %d, want %d", i, v, LatestVersion)
		}
	}
	if backupLines != 1 {
		t.Errorf("the stores reported %d backups, want 1:\n%s\n%s", backupLines, results[0].log, results[1].log)
	}
	backups := mgcBackups(t, path)
	if len(backups) != 1 {
		t.Fatalf("backups = %v, want exactly one", backups)
	}
	if got := mgcUserVersion(t, ctx, backups[0]); got != mgcOldVersion {
		t.Errorf("the backup holds schema version %d, want the old version %d", got, mgcOldVersion)
	}
	if got := mgcUserVersion(t, ctx, path); got != LatestVersion {
		t.Errorf("the database is at schema version %d, want %d", got, LatestVersion)
	}
}

func TestOpenCurrentDatabaseTakesNoBackup(t *testing.T) {
	ctx := testenv.HangContext(t)
	path := filepath.Join(t.TempDir(), "mill.db")
	s, err := Open(ctx, path, Options{migrations: migrations[:LatestVersion]})
	if err != nil {
		t.Fatalf("create the database: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close the database: %v", err)
	}
	var log bytes.Buffer
	s, err = Open(ctx, path, Options{Log: &log})
	if err != nil {
		t.Fatalf("reopen the current database: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	if log.Len() != 0 {
		t.Errorf("reopening a current database logged %q, want nothing", log.String())
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "backups")); !os.IsNotExist(err) {
		t.Errorf("reopening a current database made a backups directory (stat err %v), want none: %v", err, mgcBackups(t, path))
	}
}
