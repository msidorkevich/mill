package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	sqlite "modernc.org/sqlite"
)

// BackupKeep is how many mill-*.db backups Backup leaves in its directory.
const BackupKeep = 5

// backupTimeLayout is the timestamp in a backup's file name; text order is time order.
const backupTimeLayout = "20060102T150405Z"

// BackupName returns the file name of a backup of the given kind taken at now:
// mill-<kind>-<ts>.db, with ts the UTC time as 20060102T150405Z. Kind "manual" names a
// backup the operator asked for; MigrationBackupName names one taken before migrating.
func BackupName(kind string, now time.Time) string {
	return "mill-" + kind + "-" + now.UTC().Format(backupTimeLayout) + ".db"
}

// MigrationBackupName returns mill-v<old>-to-v<new>-<ts>.db, the name of the backup taken
// before migrating from schema version old to new.
func MigrationBackupName(old, new int, now time.Time) string {
	return BackupName(fmt.Sprintf("v%d-to-v%d", old, new), now)
}

// backupTime returns the timestamp in a backup file name; ok is false when name is not
// mill-<kind>-<ts>.db.
func backupTime(name string) (t time.Time, ok bool) {
	if !strings.HasPrefix(name, "mill-") || !strings.HasSuffix(name, ".db") {
		return time.Time{}, false
	}
	base := strings.TrimSuffix(name, ".db")
	i := strings.LastIndex(base, "-")
	if i < 0 {
		return time.Time{}, false
	}
	t, err := time.Parse(backupTimeLayout, base[i+1:])
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// Backup copies the live database to dir/name (creating dir) and returns the backup's
// path. It uses SQLite's online backup and falls back to VACUUM INTO when the driver
// offers no backup API. It then removes the oldest mill-*.db files in dir so at most
// BackupKeep remain. A failed copy leaves no file behind.
func (s *Store) Backup(ctx context.Context, dir, name string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create backup directory %s: %w", dir, err)
	}
	dst := filepath.Join(dir, name)
	if err := s.copyTo(ctx, dst); err != nil {
		// Leave no partial copy that pruning or a restore could mistake for a backup.
		for _, p := range []string{dst, dst + "-journal", dst + "-wal", dst + "-shm"} {
			if rmErr := os.Remove(p); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				err = errors.Join(err, fmt.Errorf("remove partial backup %s: %w", p, rmErr))
			}
		}
		return "", fmt.Errorf("back up the database to %s: %w", dst, err)
	}
	if err := pruneBackups(dir, BackupKeep); err != nil {
		return dst, fmt.Errorf("backed up the database to %s but could not prune %s: %w", dst, dir, err)
	}
	return dst, nil
}

// backuper is the modernc driver connection's online backup API.
type backuper interface {
	NewBackup(dstURI string) (*sqlite.Backup, error)
}

// copyTo writes a consistent copy of the database to dst.
func (s *Store) copyTo(ctx context.Context, dst string) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get a connection: %w", err)
	}
	defer conn.Close()
	supported := false
	err = conn.Raw(func(dc any) error {
		b, ok := dc.(backuper)
		if !ok {
			return nil
		}
		supported = true
		bk, err := b.NewBackup(dst)
		if err != nil {
			return fmt.Errorf("start online backup: %w", err)
		}
		if _, err := bk.Step(-1); err != nil {
			return errors.Join(fmt.Errorf("copy pages: %w", err), bk.Finish())
		}
		if err := bk.Finish(); err != nil {
			return fmt.Errorf("finish online backup: %w", err)
		}
		return nil
	})
	if err != nil || supported {
		return err
	}
	if _, err := conn.ExecContext(ctx, `VACUUM INTO ?`, dst); err != nil {
		return fmt.Errorf("vacuum into: %w", err)
	}
	return nil
}

// pruneBackups removes the oldest mill-*.db backups in dir (by the timestamp in their
// names) so at most keep remain. Files whose names carry no timestamp are left alone.
func pruneBackups(dir string, keep int) error {
	paths, err := filepath.Glob(filepath.Join(dir, "mill-*.db"))
	if err != nil {
		return err
	}
	type backup struct {
		name string
		at   time.Time
	}
	var list []backup
	for _, p := range paths {
		name := filepath.Base(p)
		if t, ok := backupTime(name); ok {
			list = append(list, backup{name, t})
		}
	}
	if len(list) <= keep {
		return nil
	}
	// Newest first; equal timestamps by name so the order is stable.
	sort.Slice(list, func(i, j int) bool {
		if !list[i].at.Equal(list[j].at) {
			return list[i].at.After(list[j].at)
		}
		return list[i].name > list[j].name
	})
	var errs []error
	for _, b := range list[keep:] {
		p := filepath.Join(dir, b.name)
		for _, f := range []string{p, p + "-wal", p + "-shm", p + "-journal"} {
			if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("remove old backup %s: %w", f, err))
			}
		}
	}
	return errors.Join(errs...)
}
