package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// importedSuffix is appended to the legacy store's file name once it is imported, so the
// legacy-store notice stops.
const importedSuffix = ".imported"

// runImport merges the current repository's legacy .mill/mill.db into the shared store: it
// backs the shared store up, imports the legacy goals (printing each goal's new ID) and
// renames the legacy file to .mill/mill.db.imported.
func runImport(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "import")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill import: %v\n", err)
		return ExitError
	}
	paths, err := project.FindContext(ctx, env.Dir)
	if err != nil {
		return fail(err)
	}
	cfg, err := config.Load(paths.Config)
	if err != nil {
		return fail(err)
	}
	shared, err := storePath(env, paths.Root)
	if err != nil {
		return fail(err)
	}
	legacy, ok := project.LegacyStore(paths, shared)
	if !ok {
		return fail(fmt.Errorf("no legacy store to import: %s does not exist or is the shared store %s itself; nothing to do", paths.DB, shared))
	}
	id, err := project.RepoIdentity(ctx, paths.Root, cfg.Remote)
	if err != nil {
		return fail(fmt.Errorf("identify the repository at %s: %w", paths.Root, err))
	}
	repo := store.Repo{Root: id.Root, Remote: id.Remote}
	if err := os.MkdirAll(filepath.Dir(shared), 0o755); err != nil {
		return fail(fmt.Errorf("create the directory of the shared store %s: %w (set MILL_DB to a writable path)", shared, err))
	}
	s, err := store.Open(ctx, shared, store.Options{Log: env.Stderr, Repo: repo})
	if err != nil {
		return fail(fmt.Errorf("open the shared store %s: %w", shared, err))
	}
	defer s.Close()

	backups := filepath.Join(filepath.Dir(shared), "backups")
	backup, err := s.Backup(ctx, backups, store.BackupName("import", time.Now()))
	if err != nil {
		return fail(fmt.Errorf("back up the shared store before importing: %w (free space or fix permissions in %s, then run mill import again)", err, backups))
	}
	fmt.Fprintf(env.Stdout, "Backed up the shared store %s to %s\n", shared, backup)

	res, err := s.ImportLegacy(ctx, legacy, repo)
	if err != nil {
		return fail(err)
	}
	for _, g := range res.Goals {
		if g.Present {
			fmt.Fprintf(env.Stdout, "%s -> %s (already in the shared store)\n", g.From, g.To)
		} else {
			fmt.Fprintf(env.Stdout, "%s -> %s\n", g.From, g.To)
		}
	}
	if err := renameImportedStore(legacy); err != nil {
		return fail(fmt.Errorf("imported %s into %s, but %w; rename it by hand so mill stops suggesting mill import (do not import it again)", legacy, shared, err))
	}
	fmt.Fprintf(env.Stdout, "Imported %d goal(s), %d task(s) and %d event(s) from %s into %s; renamed it to %s\n",
		len(res.Goals), res.Tasks, res.Events, legacy, shared, legacy+importedSuffix)
	return ExitOK
}

// renameImportedStore renames the legacy database at path, and its SQLite side files, to
// path+importedSuffix.
func renameImportedStore(path string) error {
	if err := os.Rename(path, path+importedSuffix); err != nil {
		return fmt.Errorf("rename %s: %w", path, err)
	}
	var errs []error
	for _, side := range []string{"-wal", "-shm", "-journal"} {
		err := os.Rename(path+side, path+importedSuffix+side)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("rename %s: %w", path+side, err))
		}
	}
	return errors.Join(errs...)
}
