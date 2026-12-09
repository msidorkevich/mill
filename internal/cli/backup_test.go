package cli

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// backupTRepo returns a temp git repo with mill initialized.
func backupTRepo(t *testing.T) (root string, p project.Paths) {
	t.Helper()
	root = gitRepo(t)
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	return root, project.PathsAt(root)
}

// backupTList returns the names of the mill-*.db files in the project's backups directory.
func backupTList(t *testing.T, p project.Paths) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(p.MillDir, "backups", "mill-*.db"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range m {
		m[i] = filepath.Base(m[i])
	}
	return m
}

func TestBackupCommandPrintsPathAndWritesCopy(t *testing.T) {
	t.Parallel()
	root, p := backupTRepo(t)
	r := run(t, root, nil, "backup")
	if r.code != ExitOK {
		t.Fatalf("backup: %+v", r)
	}
	path := strings.TrimSpace(r.stdout)
	if filepath.Dir(path) != filepath.Join(p.MillDir, "backups") || !strings.HasPrefix(filepath.Base(path), "mill-manual-") || !strings.HasSuffix(path, ".db") {
		t.Fatalf("printed path %q is not .mill/backups/mill-manual-<ts>.db", path)
	}
	s, err := store.Open(context.Background(), path, store.Options{})
	if err != nil {
		t.Fatalf("backup does not open as a database: %v", err)
	}
	defer s.Close()
	evs, err := s.Events(context.Background(), 0, 0)
	if err != nil || len(evs) != 1 || evs[0].Kind != "init" {
		t.Fatalf("backup events = %+v, %v", evs, err)
	}
}

func TestBackupCommandKeepsNewestFive(t *testing.T) {
	t.Parallel()
	root, p := backupTRepo(t)
	dir := filepath.Join(p.MillDir, "backups")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"20200101T000000Z", "20200102T000000Z", "20200103T000000Z", "20200104T000000Z", "20200105T000000Z", "20200106T000000Z"} {
		if err := os.WriteFile(filepath.Join(dir, "mill-manual-"+n+".db"), []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r := run(t, root, nil, "backup")
	if r.code != ExitOK {
		t.Fatalf("backup: %+v", r)
	}
	got := backupTList(t, p)
	if len(got) != store.BackupKeep {
		t.Fatalf("backups = %v, want %d", got, store.BackupKeep)
	}
	for _, gone := range []string{"20200101", "20200102"} {
		for _, n := range got {
			if strings.Contains(n, gone) {
				t.Errorf("oldest backup %s was kept: %v", gone, got)
			}
		}
	}
	if _, err := os.Stat(strings.TrimSpace(r.stdout)); err != nil {
		t.Errorf("new backup was pruned: %v", err)
	}
}

func TestBackupCommandRejectsArguments(t *testing.T) {
	t.Parallel()
	root, p := backupTRepo(t)
	r := run(t, root, nil, "backup", "extra")
	if r.code != ExitUsage || !strings.Contains(r.stderr, "unexpected arguments") {
		t.Fatalf("backup extra: %+v", r)
	}
	if got := backupTList(t, p); len(got) != 0 {
		t.Errorf("backups written despite usage error: %v", got)
	}
}

func TestBackupCommandFailureExitsNonZero(t *testing.T) {
	t.Parallel()
	root, p := backupTRepo(t)
	// A file where the backups directory belongs makes the copy fail.
	if err := os.WriteFile(filepath.Join(p.MillDir, "backups"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "backup")
	if r.code != ExitError || !strings.Contains(r.stderr, "create backup directory") || r.stdout != "" {
		t.Fatalf("backup with blocked directory: %+v", r)
	}
}

func TestOpeningOldDatabasePrintsBackupLine(t *testing.T) {
	t.Parallel()
	root, p := backupTRepo(t)
	// Rewind the database one version: drop the repo_state columns the latest migration
	// added (on_event delivery state) and set user_version back, so the next open migrates it.
	raw, err := sql.Open("sqlite", p.DB)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"ALTER TABLE repo_state DROP COLUMN event_seq",
		"ALTER TABLE repo_state DROP COLUMN event_claim_to",
		"ALTER TABLE repo_state DROP COLUMN event_claim_owner",
		"ALTER TABLE repo_state DROP COLUMN event_claim_pid",
		"ALTER TABLE repo_state DROP COLUMN event_claim_command",
		"ALTER TABLE repo_state DROP COLUMN event_claim_executable",
		"ALTER TABLE repo_state DROP COLUMN event_claim_at",
		"ALTER TABLE repo_state DROP COLUMN reported_needs",
		"PRAGMA user_version = " + strconv.Itoa(store.LatestVersion-1),
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "goal", "list")
	if r.code != ExitOK {
		t.Fatalf("goal list: %+v", r)
	}
	if n := strings.Count(r.stderr, "Backed up "); n != 1 {
		t.Fatalf("stderr has %d backup lines, want 1:\n%s", n, r.stderr)
	}
	got := backupTList(t, p)
	if len(got) != 1 || !strings.Contains(got[0], "-to-v") {
		t.Fatalf("backups = %v, want one migration backup", got)
	}
	if !strings.Contains(r.stderr, filepath.Join(p.MillDir, "backups", got[0])) {
		t.Errorf("stderr does not name %s:\n%s", got[0], r.stderr)
	}
}
