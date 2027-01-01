package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
)

// testTemplateInUse is the template Open starts fresh databases from; nil, the default, means
// Open migrates them. Only UseTestTemplate sets it.
var testTemplateInUse atomic.Pointer[testTemplate]

// UseTestTemplate makes every later Open in this process start a missing database from a copy
// of one migrated database, which the first such Open builds, instead of running all
// migrations again. Existing databases are opened as before. It cannot be switched off. It is
// test support: packages call it through storetest.UseTemplate, and mill itself never does.
func UseTestTemplate() {
	testTemplateInUse.CompareAndSwap(nil, newTestTemplate(buildTestTemplate))
}

// testTemplate is a migrated, empty database held in memory. It is safe for concurrent use.
type testTemplate struct {
	// load returns the bytes of the database file; the first call builds them.
	load func() ([]byte, error)
	// version is the LatestVersion the template was made for. Tests of this package lower
	// LatestVersion to create old databases; those are migrated.
	version int
}

// newTestTemplate returns a template that calls build once, when it is first needed. A failed
// build is not retried: every place that needs it returns the error.
func newTestTemplate(build func() ([]byte, error)) *testTemplate {
	return &testTemplate{load: sync.OnceValues(build), version: LatestVersion}
}

// buildTestTemplate migrates a database in a temporary directory and returns its file. It
// takes no context, because the result serves the whole process and not only the Open that
// needs it first.
func buildTestTemplate() (data []byte, err error) {
	dir, err := os.MkdirTemp("", "mill-db-template-")
	if err != nil {
		return nil, fmt.Errorf("create a temporary directory: %w", err)
	}
	defer func() {
		if rerr := os.RemoveAll(dir); rerr != nil {
			data, err = nil, errors.Join(err, fmt.Errorf("remove the temporary directory: %w", rerr))
		}
	}()
	path := filepath.Join(dir, "mill.db")
	s, err := openFrom(context.Background(), path, Options{}, nil)
	if err != nil {
		return nil, fmt.Errorf("migrate a new database: %w", err)
	}
	// Closing the last connection checkpoints the WAL into the file and deletes the WAL.
	if err := s.Close(); err != nil {
		return nil, fmt.Errorf("close the migrated database: %w", err)
	}
	if _, err := os.Lstat(path + "-wal"); !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("the WAL %s-wal is still there after closing the database (stat error: %v), so the file may be incomplete", path, err)
	}
	if data, err = os.ReadFile(path); err != nil {
		return nil, fmt.Errorf("read the migrated database: %w", err)
	}
	return data, nil
}

// place puts a copy of the template and the empty migration lock at path when a plain Open
// would create a new database there. Otherwise it does nothing, so the Open that follows
// behaves, and fails, as without a template. It never overwrites a file.
func (t *testTemplate) place(ctx context.Context, path string) error {
	if ctx.Err() != nil || LatestVersion != t.version || !startsFresh(path) {
		return nil
	}
	data, err := t.load()
	if err != nil {
		return fmt.Errorf("open %s: build the test database template: %w", path, err)
	}
	if err := placeTemplate(path, data); err != nil {
		return fmt.Errorf("open %s: place a copy of the test database template: %w", path, err)
	}
	return nil
}

// startsFresh reports whether Open would create a new database at path: the path is absolute,
// its directory exists, and neither the database nor a side file SQLite would read is there. It
// is false when that cannot be determined.
func startsFresh(path string) bool {
	// Open passes path in a URI, where these characters make SQLite open another file.
	if !filepath.IsAbs(path) || strings.ContainsAny(path, "?#%") {
		return false
	}
	if fi, err := os.Stat(filepath.Dir(path)); err != nil || !fi.IsDir() {
		return false
	}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return true
}

// placeTemplate writes data to a temporary file next to path and links it to path. When path
// exists by then, another opener created the database and that one is kept.
func placeTemplate(path string, data []byte) (err error) {
	// The lock comes first, so whoever sees the database also sees the lock file, as after a
	// migration. The modes are those SQLite and lockMigrations create the files with.
	lock, err := os.OpenFile(path+"-migrate.lock", os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return fmt.Errorf("create the migration lock: %w", err)
	}
	if err := lock.Close(); err != nil {
		return fmt.Errorf("close the migration lock: %w", err)
	}
	// os.CreateTemp would create the file with mode 0600, so the name is made unique here.
	tmp := fmt.Sprintf("%s-template-%d-%d", path, os.Getpid(), testTemplateCopies.Add(1))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("create the temporary copy: %w", err)
	}
	defer func() {
		if rerr := os.Remove(tmp); rerr != nil {
			err = errors.Join(err, fmt.Errorf("remove the temporary copy: %w", rerr))
		}
	}()
	_, werr := f.Write(data)
	if err := errors.Join(werr, f.Close()); err != nil {
		return fmt.Errorf("write the temporary copy: %w", err)
	}
	if err := os.Link(tmp, path); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("link the temporary copy to the database path: %w", err)
	}
	return nil
}

// testTemplateCopies numbers the temporary copies of this process.
var testTemplateCopies atomic.Int64
