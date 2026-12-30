package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// storePath returns the shared store's path: env.StorePath when set (a relative value is
// resolved against root), else project.StorePath.
func storePath(env Env, root string) (string, error) {
	if env.StorePath != "" {
		if filepath.IsAbs(env.StorePath) {
			return filepath.Clean(env.StorePath), nil
		}
		return filepath.Join(root, env.StorePath), nil
	}
	return project.StorePath(os.Getenv, env.Home, root)
}

// openStore opens the shared store scoped to the repository at paths.Root. When the shared
// store does not exist yet and the repository has a legacy .mill/mill.db, that store is backed
// up, copied to the shared path and its goals and tasks assigned to this repository. When a
// legacy store remains next to an existing shared store, one notice suggests `mill import`.
func openStore(ctx context.Context, env Env, paths project.Paths, cfg config.Config) (*store.Store, error) {
	path, err := storePath(env, paths.Root)
	if err != nil {
		return nil, err
	}
	id, err := project.RepoIdentity(ctx, paths.Root, cfg.Remote)
	if err != nil {
		return nil, fmt.Errorf("identify the repository at %s: %w", paths.Root, err)
	}
	repo := store.Repo{Root: id.Root, Remote: id.Remote}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create the directory of the shared store %s: %w (set MILL_DB to a writable path)", path, err)
	}
	legacy, hasLegacy := project.LegacyStore(paths, path)
	_, statErr := os.Stat(path)
	switch {
	case statErr == nil:
		if hasLegacy {
			fmt.Fprintf(env.Stderr, "Legacy store %s is not in the shared store %s; run `mill import` to merge it\n", legacy, path)
		}
	case !errors.Is(statErr, os.ErrNotExist):
		return nil, fmt.Errorf("check the shared store %s: %w", path, statErr)
	case hasLegacy:
		return migrateLegacyStore(ctx, env, paths, legacy, path, repo)
	}
	s, err := store.Open(ctx, path, store.Options{Log: env.Stderr, Repo: repo})
	if err != nil {
		env.schema.recordOpenErr(err)
		return nil, err
	}
	env.schema.opened(s)
	return s, nil
}

// migrateLegacyStore backs the legacy store up into its .mill/backups, copies it to the shared
// path, opens it there and assigns repo to its goals and tasks. On failure no shared store is
// left behind.
func migrateLegacyStore(ctx context.Context, env Env, paths project.Paths, legacy, path string, repo store.Repo) (*store.Store, error) {
	old, err := store.Open(ctx, legacy, store.Options{Log: env.Stderr})
	if err != nil {
		env.schema.recordOpenErr(err)
		return nil, fmt.Errorf("open the legacy store %s to move it to the shared store: %w", legacy, err)
	}
	backup, err := old.Backup(ctx, filepath.Join(paths.MillDir, "backups"), store.BackupName("manual", time.Now()))
	if closeErr := old.Close(); closeErr != nil && err == nil {
		err = fmt.Errorf("close the legacy store %s: %w", legacy, closeErr)
	}
	if err != nil {
		return nil, fmt.Errorf("back up the legacy store %s before moving it to the shared store %s: %w (free space or fix permissions in %s, then retry)", legacy, path, err, paths.MillDir)
	}
	fail := func(err error) (*store.Store, error) {
		if rmErr := removeStoreFiles(path); rmErr != nil {
			err = errors.Join(err, rmErr)
		}
		return nil, fmt.Errorf("move the legacy store %s to the shared store %s: %w (the legacy store is unchanged; fix the cause and retry)", legacy, path, err)
	}
	if err := copyFileAtomic(backup, path); err != nil {
		return fail(err)
	}
	s, err := store.Open(ctx, path, store.Options{Log: env.Stderr, Repo: repo})
	if err != nil {
		env.schema.recordOpenErr(err)
		return fail(err)
	}
	env.schema.opened(s)
	if _, err := s.AssignRepo(ctx, repo); err != nil {
		return fail(errors.Join(err, s.Close()))
	}
	moved, err := moveLegacyFilesToBackups(legacy, filepath.Join(paths.MillDir, "backups"), time.Now())
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	fmt.Fprintf(env.Stderr, "Moved %s to the shared store %s (backup %s; legacy store moved to %s)\n", legacy, path, backup, moved)
	return s, nil
}

// moveLegacyFilesToBackups renames the legacy database and its -wal and -shm files into dir as
// legacy-<timestamp>-<name>, picking a timestamp for which no target exists. It returns the new
// path of the database.
func moveLegacyFilesToBackups(legacy, dir string, now time.Time) (string, error) {
	suffixes := []string{"", "-wal", "-shm"}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create %s to move the legacy store %s into: %w (the data is already in the shared store; move %s and its -wal and -shm files into %s by hand)", dir, legacy, err, legacy, dir)
	}
	var prefix string
	for n := 0; ; n++ {
		prefix = "legacy-" + now.UTC().Format("20060102T150405Z")
		if n > 0 {
			prefix = fmt.Sprintf("%s-%d", prefix, n)
		}
		taken := false
		for _, suf := range suffixes {
			target := filepath.Join(dir, prefix+"-"+filepath.Base(legacy)+suf)
			if _, err := os.Lstat(target); err == nil {
				taken = true
			} else if !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("check %s: %w (the data is already in the shared store; move %s into %s by hand)", target, err, legacy, dir)
			}
		}
		if !taken {
			break
		}
	}
	var moved string
	for _, suf := range suffixes {
		src := legacy + suf
		if _, err := os.Lstat(src); errors.Is(err, os.ErrNotExist) {
			continue
		}
		dst := filepath.Join(dir, prefix+"-"+filepath.Base(legacy)+suf)
		if err := os.Rename(src, dst); err != nil {
			return "", fmt.Errorf("move the legacy file %s to %s: %w (the data is already in the shared store; move %s into %s by hand, or `mill import` will keep reporting it)", src, dst, err, src, dir)
		}
		if suf == "" {
			moved = dst
		}
	}
	return moved, nil
}

// copyFileAtomic copies src to dst through a temporary file in dst's directory, so dst either
// does not exist or is a complete copy.
func copyFileAtomic(src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create a temporary file next to %s: %w", dst, err)
	}
	defer func() {
		if err != nil {
			if rmErr := os.Remove(tmp.Name()); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				err = errors.Join(err, fmt.Errorf("remove %s: %w", tmp.Name(), rmErr))
			}
		}
	}()
	if _, err := io.Copy(tmp, in); err != nil {
		return errors.Join(fmt.Errorf("copy %s to %s: %w", src, tmp.Name(), err), tmp.Close())
	}
	if err := tmp.Sync(); err != nil {
		return errors.Join(fmt.Errorf("sync %s: %w", tmp.Name(), err), tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmp.Name(), err)
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmp.Name(), dst, err)
	}
	return nil
}

// removeStoreFiles removes the database at path and its SQLite side files.
func removeStoreFiles(path string) error {
	var errs []error
	for _, p := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove %s: %w", p, err))
		}
	}
	return errors.Join(errs...)
}
