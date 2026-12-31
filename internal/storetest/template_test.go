package storetest

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func TestUseTemplateStartsFreshDatabasesWithoutMigrating(t *testing.T) {
	UseTemplate()
	UseTemplate() // a second call changes nothing
	ctx := context.Background()
	for _, name := range []string{"a.db", "b.db"} {
		path := filepath.Join(t.TempDir(), name)
		s, err := store.Open(ctx, path, store.Options{})
		if err != nil {
			t.Fatalf("Open %s: %v", name, err)
		}
		t.Cleanup(func() { s.Close() })
		if v, err := s.SchemaVersion(ctx); err != nil || v != store.LatestVersion {
			t.Errorf("%s: schema version = %d, %v, want %d", name, v, err, store.LatestVersion)
		}
		// Migrating writes through the WAL; a copy of the template opens with an empty one.
		fi, err := os.Stat(path + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		if fi.Size() != 0 {
			t.Errorf("%s: the WAL holds %d bytes after Open, want 0: the database was migrated, not copied", name, fi.Size())
		}
		if _, err := s.AppendEvent(ctx, "note", "", "", nil); err != nil {
			t.Errorf("%s: append an event: %v", name, err)
		}
		evs, err := s.Events(ctx, 0, 0)
		if err != nil || len(evs) != 1 {
			t.Errorf("%s: events = %v, %v, want only its own one", name, evs, err)
		}
	}
}
