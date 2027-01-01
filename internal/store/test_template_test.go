package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// dbtmplNew returns a template of its own and the number of times it was built.
func dbtmplNew() (*testTemplate, *atomic.Int32) {
	builds := new(atomic.Int32)
	return newTestTemplate(func() ([]byte, error) {
		builds.Add(1)
		return buildTestTemplate()
	}), builds
}

// dbtmplUnused returns a template that fails the test when it is needed.
func dbtmplUnused(t *testing.T) *testTemplate {
	return newTestTemplate(func() ([]byte, error) {
		t.Error("the template was used")
		return nil, errors.New("the template must not be used")
	})
}

func dbtmplOpen(t *testing.T, ctx context.Context, path string, opts Options, tmpl *testTemplate) *Store {
	t.Helper()
	s, err := openFrom(ctx, path, opts, tmpl)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// dbtmplRows returns every row of query, each formatted with its column names.
func dbtmplRows(t *testing.T, ctx context.Context, s *Store, query string) []string {
	t.Helper()
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	var out []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		out = append(out, fmt.Sprintf("%q %#v", cols, vals))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out
}

// dbtmplContents returns what the database holds: the schema, the versions, the journal mode
// and the rows of every table, by name.
func dbtmplContents(t *testing.T, ctx context.Context, s *Store) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, q := range []string{
		"SELECT * FROM sqlite_master ORDER BY type, name",
		"PRAGMA user_version",
		"PRAGMA journal_mode",
		"SELECT * FROM schema_min_reader",
	} {
		out[q] = dbtmplRows(t, ctx, s, q)
		if len(out[q]) == 0 {
			t.Fatalf("%s returned no rows", q)
		}
	}
	rows, err := s.db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	for _, name := range tables {
		out["table "+name] = dbtmplRows(t, ctx, s, `SELECT * FROM "`+name+`"`)
	}
	return out
}

// dbtmplFiles returns the name and mode of every file in dir.
func dbtmplFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fi.Name()+" "+fi.Mode().String())
	}
	return out
}

func TestTemplateDatabaseEqualsMigratedOne(t *testing.T) {
	ctx := testenv.HangContext(t)
	repo := Repo{Root: "/repo", Remote: "origin"}
	tmpl, builds := dbtmplNew()
	migratedPath := filepath.Join(t.TempDir(), "mill.db")
	copiedPath := filepath.Join(t.TempDir(), "mill.db")
	migrated := dbtmplOpen(t, ctx, migratedPath, Options{Repo: repo}, nil)
	copied := dbtmplOpen(t, ctx, copiedPath, Options{Repo: repo}, tmpl)
	if builds.Load() != 1 {
		t.Fatalf("the template was built %d times, want 1", builds.Load())
	}

	compareFiles := func(when string) {
		t.Helper()
		want, got := dbtmplFiles(t, filepath.Dir(migratedPath)), dbtmplFiles(t, filepath.Dir(copiedPath))
		if !reflect.DeepEqual(got, want) {
			t.Errorf("files %s = %q, want %q", when, got, want)
		}
	}
	compareFiles("while open")
	want, got := dbtmplContents(t, ctx, migrated), dbtmplContents(t, ctx, copied)
	for key := range want {
		if !reflect.DeepEqual(got[key], want[key]) {
			t.Errorf("%s:\n got %q\nwant %q", key, got[key], want[key])
		}
	}
	if len(got) != len(want) {
		t.Errorf("the copy has %d tables and settings, want %d", len(got), len(want))
	}
	if err := errors.Join(migrated.Close(), copied.Close()); err != nil {
		t.Fatal(err)
	}
	compareFiles("after Close")
	lock, err := os.ReadFile(copiedPath + "-migrate.lock")
	if err != nil || len(lock) != 0 {
		t.Errorf("the migration lock holds %q, %v, want an empty file", lock, err)
	}
}

func TestTemplateIsBuiltOnceForParallelDatabasesThatShareNoData(t *testing.T) {
	ctx := testenv.HangContext(t)
	tmpl, builds := dbtmplNew()
	dir := t.TempDir()
	const n = 8
	stores := make([]*Store, n)
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			stores[i], errs[i] = openFrom(ctx, filepath.Join(dir, fmt.Sprintf("%d.db", i)), Options{}, tmpl)
			if errs[i] == nil {
				_, errs[i] = stores[i].AppendEvent(ctx, fmt.Sprintf("note-%d", i), "", "", nil)
			}
		})
	}
	close(start)
	wg.Wait()
	for i, s := range stores {
		if s != nil {
			t.Cleanup(func() { s.Close() })
		}
		if errs[i] != nil {
			t.Fatalf("database %d: %v", i, errs[i])
		}
	}
	// One more, opened after the others wrote, still starts empty.
	late := dbtmplOpen(t, ctx, filepath.Join(dir, "late.db"), Options{}, tmpl)
	if evs, err := late.Events(ctx, 0, 0); err != nil || len(evs) != 0 {
		t.Errorf("a later database has events %v, %v, want none", evs, err)
	}
	for i, s := range stores {
		evs, err := s.Events(ctx, 0, 0)
		if err != nil || len(evs) != 1 || evs[0].Kind != fmt.Sprintf("note-%d", i) {
			t.Errorf("database %d has events %v, %v, want only its own", i, evs, err)
		}
	}
	if builds.Load() != 1 {
		t.Errorf("the template was built %d times, want 1", builds.Load())
	}
}

func TestParallelTemplateOpensOfOnePathShareTheDatabase(t *testing.T) {
	ctx := testenv.HangContext(t)
	tmpl, _ := dbtmplNew()
	dir := t.TempDir()
	path := filepath.Join(dir, "mill.db")
	const n = 8
	stores := make([]*Store, n)
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			stores[i], errs[i] = openFrom(ctx, path, Options{}, tmpl)
			if errs[i] == nil {
				_, errs[i] = stores[i].AppendEvent(ctx, "note", "", "", nil)
			}
		})
	}
	close(start)
	wg.Wait()
	for i, s := range stores {
		if s != nil {
			t.Cleanup(func() { s.Close() })
		}
		if errs[i] != nil {
			t.Errorf("opener %d: %v", i, errs[i])
		}
	}
	if t.Failed() {
		return
	}
	// A copy placed over the database would lose the events written before it.
	for i, s := range stores {
		if evs, err := s.Events(ctx, 0, 0); err != nil || len(evs) != n {
			t.Errorf("opener %d sees %d events, %v, want %d", i, len(evs), err, n)
		}
	}
	for _, f := range dbtmplFiles(t, dir) {
		if strings.Contains(f, "-template-") {
			t.Errorf("the temporary copy %s was left behind", f)
		}
	}
}

func TestTemplateKeepsADatabaseCreatedWhileItIsBuilt(t *testing.T) {
	ctx := testenv.HangContext(t)
	path := filepath.Join(t.TempDir(), "mill.db")
	// The build runs after open found no database at path, so the link must lose.
	tmpl := newTestTemplate(func() ([]byte, error) {
		s, err := openFrom(ctx, path, Options{}, nil)
		if err != nil {
			return nil, err
		}
		_, err = s.AppendEvent(ctx, "first", "", "", nil)
		if err := errors.Join(err, s.Close()); err != nil {
			return nil, err
		}
		return buildTestTemplate()
	})
	s := dbtmplOpen(t, ctx, path, Options{}, tmpl)
	evs, err := s.Events(ctx, 0, 0)
	if err != nil || len(evs) != 1 || evs[0].Kind != "first" {
		t.Errorf("events = %v, %v, want the one of the opener that won", evs, err)
	}
	for _, f := range dbtmplFiles(t, filepath.Dir(path)) {
		if strings.Contains(f, "-template-") {
			t.Errorf("the temporary copy %s was left behind", f)
		}
	}
}

func TestTemplateIsNotUsedForExistingDatabases(t *testing.T) {
	ctx := testenv.HangContext(t)

	t.Run("current", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mill.db")
		s := dbtmplOpen(t, ctx, path, Options{}, nil)
		if _, err := s.AppendEvent(ctx, "kept", "", "", nil); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s = dbtmplOpen(t, ctx, path, Options{}, dbtmplUnused(t))
		if evs, err := s.Events(ctx, 0, 0); err != nil || len(evs) != 1 || evs[0].Kind != "kept" {
			t.Errorf("events = %v, %v, want the one written before", evs, err)
		}
	})
	t.Run("outdated", func(t *testing.T) {
		path := mgcOutdatedDB(t, ctx)
		var log bytes.Buffer
		s := dbtmplOpen(t, ctx, path, Options{Log: &log}, dbtmplUnused(t))
		if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
			t.Errorf("schema version = %d, %v, want %d", v, err, LatestVersion)
		}
		if len(mgcBackups(t, path)) != 1 || !strings.Contains(log.String(), "Backed up ") {
			t.Errorf("backups = %v, log = %q, want the backup of a real migration", mgcBackups(t, path), log.String())
		}
	})
	t.Run("empty file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mill.db")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		s := dbtmplOpen(t, ctx, path, Options{}, dbtmplUnused(t))
		if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
			t.Errorf("schema version = %d, %v, want %d", v, err, LatestVersion)
		}
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("the file changed: %v, %v, want its mode 0600 kept", fi, err)
		}
	})
}

func TestTemplateIsNotUsedWithExplicitMigrations(t *testing.T) {
	ctx := testenv.HangContext(t)
	for _, n := range []int{mgcOldVersion, LatestVersion} {
		s := dbtmplOpen(t, ctx, filepath.Join(t.TempDir(), "mill.db"), Options{migrations: migrations[:n]}, dbtmplUnused(t))
		if v, err := s.SchemaVersion(ctx); err != nil || v != n {
			t.Errorf("schema version = %d, %v, want %d", v, err, n)
		}
	}
}

func TestTemplateIsNotUsedWhileLatestVersionIsLowered(t *testing.T) {
	// Serial: swaps the package-level LatestVersion that every Open reads.
	ctx := testenv.HangContext(t)
	tmpl := dbtmplUnused(t)
	saved := LatestVersion
	t.Cleanup(func() { LatestVersion = saved })
	LatestVersion = mgcOldVersion
	s := dbtmplOpen(t, ctx, filepath.Join(t.TempDir(), "mill.db"), Options{}, tmpl)
	if v, err := s.SchemaVersion(ctx); err != nil || v != mgcOldVersion {
		t.Errorf("schema version = %d, %v, want %d", v, err, mgcOldVersion)
	}
}

func TestTemplateIsNotUsedForARelativePath(t *testing.T) {
	ctx := testenv.HangContext(t)
	t.Chdir(t.TempDir())
	dbtmplOpen(t, ctx, "mill.db", Options{}, dbtmplUnused(t))
}

// TestTemplateLeavesUnusualPathsToOpen opens the same path with and without a template and
// wants the same result and the same files.
func TestTemplateLeavesUnusualPathsToOpen(t *testing.T) {
	ctx := testenv.HangContext(t)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	cases := []struct {
		name    string
		ctx     context.Context
		path    string            // relative to the test's directory
		files   map[string]string // created before the open
		wantErr bool
	}{
		{name: "missing directory", ctx: ctx, path: "missing/mill.db", wantErr: true},
		{name: "directory is a file", ctx: ctx, path: "file/mill.db", files: map[string]string{"file": "x"}, wantErr: true},
		{name: "stray WAL", ctx: ctx, path: "mill.db", files: map[string]string{"mill.db-wal": "stray"}},
		{name: "stray shared memory", ctx: ctx, path: "mill.db", files: map[string]string{"mill.db-shm": "stray"}},
		{name: "stray journal", ctx: ctx, path: "mill.db", files: map[string]string{"mill.db-journal": "stray"}},
		{name: "cancelled context", ctx: cancelled, path: "mill.db", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			run := func(tmpl *testTemplate) (string, []string) {
				dir := t.TempDir()
				for name, body := range c.files {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				s, err := openFrom(c.ctx, filepath.Join(dir, c.path), Options{}, tmpl)
				if err != nil {
					return strings.ReplaceAll(err.Error(), dir, "DIR"), dbtmplFiles(t, dir)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				return "", dbtmplFiles(t, dir)
			}
			wantErr, wantFiles := run(nil)
			if (wantErr != "") != c.wantErr {
				t.Fatalf("without a template the error is %q, want an error: %v", wantErr, c.wantErr)
			}
			gotErr, gotFiles := run(dbtmplUnused(t))
			if gotErr != wantErr {
				t.Errorf("error = %q, want %q", gotErr, wantErr)
			}
			if !reflect.DeepEqual(gotFiles, wantFiles) {
				t.Errorf("files = %q, want %q", gotFiles, wantFiles)
			}
		})
	}
}

func TestTemplateBuildFailureFailsOpen(t *testing.T) {
	ctx := testenv.HangContext(t)
	cause := errors.New("disk full")
	tmpl := newTestTemplate(func() ([]byte, error) { return nil, cause })
	dir := t.TempDir()
	for range 2 {
		s, err := openFrom(ctx, filepath.Join(dir, "mill.db"), Options{}, tmpl)
		if err == nil {
			s.Close()
			t.Fatal("open succeeded without a template, want the build failure")
		}
		if !errors.Is(err, cause) || !strings.Contains(err.Error(), "build the test database template") {
			t.Errorf("error = %v, want it to name the template build and its cause", err)
		}
	}
	if files := dbtmplFiles(t, dir); len(files) != 0 {
		t.Errorf("files = %q, want none", files)
	}
}

func TestOpenMigratesFreshDatabasesWhenNoTemplateIsSwitchedOn(t *testing.T) {
	// Serial: switches the package-level template off, in case TestMain switched it on.
	ctx := testenv.HangContext(t)
	saved := testTemplateInUse.Swap(nil)
	t.Cleanup(func() { testTemplateInUse.Store(saved) })
	path := filepath.Join(t.TempDir(), "mill.db")
	s, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	// Migrating writes through the WAL; a copied database opens with an empty one.
	fi, err := os.Stat(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() == 0 {
		t.Error("the WAL is empty after Open, want the writes of the migrations")
	}
}

func TestOpenHelperStartsAFreshDatabaseFromThePackageTemplate(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "mill.db")
	open(t, path)
	// A copied database opens with an empty WAL; migrating writes through it.
	fi, err := os.Stat(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != 0 {
		t.Errorf("the WAL holds %d bytes after open, want none: the database was migrated, not copied", fi.Size())
	}
}
