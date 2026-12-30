package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

func TestCheckSchemaReportsNewerUnreadableSchema(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	s, err := openWith(ctx, path, migrations[:LatestVersion])
	if err != nil {
		t.Fatalf("open at the build's version: %v", err)
	}
	defer s.Close()
	if err := s.CheckSchema(ctx); err != nil {
		t.Fatalf("CheckSchema on the current schema = %v, want nil", err)
	}

	newer, err := openWith(ctx, path, withExtra(
		migration{Additive: false, SQL: `UPDATE goals SET title = upper(title);`},
		migration{Additive: true, SQL: `CREATE TABLE future_things (id TEXT PRIMARY KEY);`},
	))
	if err != nil {
		t.Fatalf("migrate with the longer list: %v", err)
	}
	if err := newer.Close(); err != nil {
		t.Fatal(err)
	}

	err = s.CheckSchema(ctx)
	var sn *SchemaNewerError
	if !errors.As(err, &sn) {
		t.Fatalf("CheckSchema = %v, want a *SchemaNewerError", err)
	}
	if sn.DB != LatestVersion+2 || sn.Known != LatestVersion {
		t.Errorf("SchemaNewerError = %+v, want DB %d, Known %d", *sn, LatestVersion+2, LatestVersion)
	}
	if !errors.Is(err, ErrSchemaNewer) {
		t.Errorf("errors.Is(%v, ErrSchemaNewer) = false", err)
	}
	want := fmt.Sprintf("the mill database was migrated by a newer mill (schema %d, this binary knows %d): restart onto the new binary", LatestVersion+2, LatestVersion)
	if err.Error() != want {
		t.Errorf("message = %q, want %q", err.Error(), want)
	}
}

func TestCheckSchemaAcceptsAdditiveNewerSchema(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	s, err := openWith(ctx, path, migrations[:LatestVersion])
	if err != nil {
		t.Fatalf("open at the build's version: %v", err)
	}
	defer s.Close()

	newer, err := openWith(ctx, path, withExtra(
		migration{Additive: true, SQL: `CREATE TABLE future_things (id TEXT PRIMARY KEY);`},
	))
	if err != nil {
		t.Fatalf("migrate with the longer list: %v", err)
	}
	if err := newer.Close(); err != nil {
		t.Fatal(err)
	}

	if v, _ := s.SchemaVersion(ctx); v != LatestVersion+1 {
		t.Fatalf("schema version = %d, want %d", v, LatestVersion+1)
	}
	if err := s.CheckSchema(ctx); err != nil {
		t.Fatalf("CheckSchema after an additive migration = %v, want nil", err)
	}
}

func TestOpenRefusesNewerSchemaWithRestartMessage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	s, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := SimulateNewerSchema(ctx, s, LatestVersion+3, LatestVersion+2); err != nil {
		t.Fatalf("SimulateNewerSchema: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	_, err = Open(ctx, path, Options{})
	var sn *SchemaNewerError
	if !errors.As(err, &sn) || !errors.Is(err, ErrSchemaNewer) {
		t.Fatalf("Open = %v, want a *SchemaNewerError matching ErrSchemaNewer", err)
	}
	want := fmt.Sprintf("the mill database was migrated by a newer mill (schema %d, this binary knows %d): restart onto the new binary", LatestVersion+3, LatestVersion)
	if err.Error() != want {
		t.Errorf("message = %q, want %q", err.Error(), want)
	}
}

func TestOpenAcceptsNewerSchemaReadableByMinimumReader(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	s, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := SimulateNewerSchema(ctx, s, LatestVersion+3, LatestVersion); err != nil {
		t.Fatalf("SimulateNewerSchema: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatalf("Open of a newer schema readable by this binary: %v", err)
	}
	defer s2.Close()
	if err := s2.CheckSchema(ctx); err != nil {
		t.Errorf("CheckSchema = %v, want nil", err)
	}
}

func TestCommandsRenameMigrationIsNotAdditive(t *testing.T) {
	t.Parallel()
	i := -1
	for j, m := range migrations {
		if fmt.Sprintf("%p", m.Backfill) == fmt.Sprintf("%p", migrateCommands) {
			i = j
		}
	}
	if i < 0 {
		t.Fatal("no migration renames keeper_work to commands")
	}
	if migrations[i].Additive {
		t.Errorf("migration %d (keeper_work -> commands) is Additive; an older mill would read and write keeper_work", i+1)
	}
	if min := minReaderVersion(migrations[:LatestVersion]); min < i+1 {
		t.Errorf("min_reader = %d, want at least %d so older binaries are refused", min, i+1)
	}
}
