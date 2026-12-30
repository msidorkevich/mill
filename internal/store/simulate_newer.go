package store

import (
	"context"
	"fmt"
)

// SimulateNewerSchema makes the database of s look as if a newer mill had migrated it to
// version with the given minimum reader version: it records version and minReader in
// schema_min_reader and sets PRAGMA user_version, as a newer mill's migration would. It is
// test support for packages that need a newer database without writing SQL.
func SimulateNewerSchema(ctx context.Context, s *Store, version, minReader int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("simulate schema %d: begin transaction: %w", version, err)
	}
	if _, err := tx.ExecContext(ctx, minReaderTable); err != nil {
		tx.Rollback()
		return fmt.Errorf("simulate schema %d: create schema_min_reader: %w", version, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schema_min_reader (id, version, min_reader) VALUES (1, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET version = excluded.version, min_reader = excluded.min_reader`,
		version, minReader); err != nil {
		tx.Rollback()
		return fmt.Errorf("simulate schema %d: record minimum reader version %d: %w", version, minReader, err)
	}
	// PRAGMA does not accept bound parameters; version is an int.
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
		tx.Rollback()
		return fmt.Errorf("simulate schema %d: set schema version: %w", version, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("simulate schema %d: commit: %w", version, err)
	}
	return nil
}
