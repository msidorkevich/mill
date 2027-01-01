package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// assertEventsKindIndex fails unless the store has an index on events(kind, seq).
func assertEventsKindIndex(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	rows, err := s.DB().QueryContext(ctx, `SELECT name FROM pragma_index_list('events')`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	for _, name := range names {
		crows, err := s.DB().QueryContext(ctx, `SELECT name FROM pragma_index_info(?) ORDER BY seqno`, name)
		if err != nil {
			t.Fatal(err)
		}
		var cols []string
		for crows.Next() {
			var c string
			if err := crows.Scan(&c); err != nil {
				t.Fatal(err)
			}
			cols = append(cols, c)
		}
		if err := crows.Err(); err != nil {
			t.Fatal(err)
		}
		crows.Close()
		if strings.Join(cols, ",") == "kind,seq" {
			return
		}
	}
	t.Fatalf("no index on events(kind, seq); events indexes: %v", names)
}

func TestFreshStoreHasEventsKindIndex(t *testing.T) {
	t.Parallel()
	assertEventsKindIndex(t, openMigrated(t, filepath.Join(t.TempDir(), "mill.db")))
}

func TestMigrationAddsEventsKindIndexToPreviousSchema(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	i := -1
	for n, m := range migrations[:LatestVersion] {
		if strings.Contains(m.SQL, "events_kind_seq") {
			i = n
		}
	}
	if i < 0 || !migrations[i].Additive {
		t.Fatalf("migration %d (events kind index) is missing or not marked Additive", i+1)
	}
	path := filepath.Join(t.TempDir(), "mill.db")
	old, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.AppendEvent(ctx, "goal-created", "", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s := open(t, path)
	if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, LatestVersion)
	}
	assertEventsKindIndex(t, s)
	ev, ok, err := s.LatestEvent(ctx, "goal-created")
	if err != nil || !ok || ev.Kind != "goal-created" {
		t.Fatalf("LatestEvent after migration = %+v, %v, %v; want the goal-created event", ev, ok, err)
	}
}
