package store

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// extraMigration is a pending migration a newer mill would apply.
var extraMigration = migration{Additive: true, SQL: `CREATE TABLE extra (id INTEGER PRIMARY KEY);`}

// seedOldDatabase creates a database at the build's schema version holding one goal, so a
// list with one more migration has a pending step.
func seedOldDatabase(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	s, err := openWith(ctx, path, migrations[:LatestVersion])
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := s.DB().ExecContext(ctx,
		`INSERT INTO goals (id, title, status, created_at, updated_at) VALUES ('g1', 'old goal', 'open', 'x', 'x')`); err != nil {
		t.Fatalf("seed goal: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func listBackups(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func TestOpenBacksUpBeforeMigrating(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "mill.db")
	seedOldDatabase(t, ctx, path)

	var log bytes.Buffer
	s, err := Open(ctx, path, Options{Now: func() time.Time { return fixed }, Log: &log,
		migrations: withExtra(extraMigration)})
	if err != nil {
		t.Fatalf("open with pending migration: %v", err)
	}
	defer s.Close()
	if v, _ := s.SchemaVersion(ctx); v != LatestVersion+1 {
		t.Fatalf("schema version = %d, want %d", v, LatestVersion+1)
	}

	name := MigrationBackupName(LatestVersion, LatestVersion+1, fixed)
	wantName := "mill-v" + itoa(LatestVersion) + "-to-v" + itoa(LatestVersion+1) + "-" +
		fixed.UTC().Format("20060102T150405Z") + ".db"
	if name != wantName {
		t.Fatalf("backup name = %q, want %q", name, wantName)
	}
	backupPath := filepath.Join(dir, "backups", name)
	if got := listBackups(t, filepath.Join(dir, "backups")); len(got) != 1 || got[0] != name {
		t.Fatalf("backups = %v, want [%s]", got, name)
	}
	wantLog := "Backed up " + path + " to " + backupPath + " before migrating v" + itoa(LatestVersion) +
		" to v" + itoa(LatestVersion+1) + "\n"
	if log.String() != wantLog {
		t.Fatalf("log = %q, want %q", log.String(), wantLog)
	}

	// The backup opens as a valid database at the old version with the old rows.
	b, err := openWith(ctx, backupPath, migrations[:LatestVersion])
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	defer b.Close()
	if v, _ := b.SchemaVersion(ctx); v != LatestVersion {
		t.Fatalf("backup schema version = %d, want %d", v, LatestVersion)
	}
	var title string
	if err := b.DB().QueryRowContext(ctx, `SELECT title FROM goals WHERE id = 'g1'`).Scan(&title); err != nil || title != "old goal" {
		t.Fatalf("backup goal = %q, %v; want old goal", title, err)
	}
	var n int
	if err := b.DB().QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE name = 'extra'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("backup has the new table (count %d, err %v); want the old schema", n, err)
	}
	var check string
	if err := b.DB().QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&check); err != nil || check != "ok" {
		t.Fatalf("backup integrity_check = %q, %v", check, err)
	}
}

func TestOpenWithoutPendingMigrationMakesNoBackup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "mill.db")
	seedOldDatabase(t, ctx, path)

	var log bytes.Buffer
	s, err := Open(ctx, path, Options{Now: func() time.Time { return fixed }, Log: &log,
		migrations: migrations[:LatestVersion]})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	s.Close()
	if got := listBackups(t, filepath.Join(dir, "backups")); len(got) != 0 {
		t.Fatalf("backups = %v, want none", got)
	}
	if log.Len() != 0 {
		t.Fatalf("log = %q, want empty", log.String())
	}
}

func TestFreshDatabaseIsNotBackedUp(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	var log bytes.Buffer
	s, err := Open(ctx, filepath.Join(dir, "mill.db"), Options{Now: func() time.Time { return fixed }, Log: &log,
		migrations: migrations[:LatestVersion]})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	s.Close()
	if got := listBackups(t, filepath.Join(dir, "backups")); len(got) != 0 {
		t.Fatalf("backups = %v, want none", got)
	}
	if log.Len() != 0 {
		t.Fatalf("log = %q, want empty", log.String())
	}
}

func TestFailedBackupStopsMigration(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "mill.db")
	seedOldDatabase(t, ctx, path)
	// A file where the backups directory should be.
	if err := os.WriteFile(filepath.Join(dir, "backups"), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	var log bytes.Buffer
	_, err := Open(ctx, path, Options{Now: func() time.Time { return fixed }, Log: &log,
		migrations: withExtra(extraMigration)})
	if err == nil {
		t.Fatal("open succeeded; want the failed backup to stop it")
	}
	for _, want := range []string{"backup", "nothing was migrated", filepath.Join(dir, "backups")} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
	if log.Len() != 0 {
		t.Fatalf("log = %q, want empty", log.String())
	}

	s, err := openWith(ctx, path, migrations[:LatestVersion])
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	if v, _ := s.SchemaVersion(ctx); v != LatestVersion {
		t.Fatalf("schema version = %d, want unchanged %d", v, LatestVersion)
	}
}

func TestBackupKeepsNewestFive(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := openWith(ctx, filepath.Join(dir, "mill.db"), migrations[:LatestVersion])
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	bdir := filepath.Join(dir, "backups")
	if err := os.MkdirAll(bdir, 0o755); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// Older files written out of order, so the name's timestamp decides, not write order.
	for _, h := range []int{3, 1, 5, 2, 4} {
		name := BackupName("manual", base.Add(time.Duration(h)*time.Hour))
		if err := os.WriteFile(filepath.Join(bdir, name), []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	other := filepath.Join(bdir, "notes.txt")
	if err := os.WriteFile(other, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	newest := MigrationBackupName(1, 2, base.Add(6*time.Hour))
	got, err := s.Backup(ctx, bdir, newest)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if got != filepath.Join(bdir, newest) {
		t.Fatalf("backup path = %q, want %q", got, filepath.Join(bdir, newest))
	}
	want := []string{
		BackupName("manual", base.Add(2*time.Hour)),
		BackupName("manual", base.Add(3*time.Hour)),
		BackupName("manual", base.Add(4*time.Hour)),
		BackupName("manual", base.Add(5*time.Hour)),
		newest,
		"notes.txt",
	}
	sort.Strings(want)
	if names := listBackups(t, bdir); strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("backups = %v, want %v", names, want)
	}
	if BackupKeep != 5 {
		t.Fatalf("BackupKeep = %d, want 5", BackupKeep)
	}
	if n := BackupName("manual", base); n != "mill-manual-20260101T000000Z.db" {
		t.Fatalf("manual backup name = %q", n)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
