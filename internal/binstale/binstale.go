// Package binstale detects that a file, typically the running mill binary,
// was replaced on disk after it was first observed.
package binstale

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
	"time"
)

// Watch remembers the identity of a file at the time New was called.
type Watch struct {
	path string
	stat func(string) (os.FileInfo, error)
	id   identity
}

type identity struct {
	hasInode bool
	dev, ino uint64
	size     int64
	mtime    time.Time
}

func identify(fi os.FileInfo) identity {
	id := identity{size: fi.Size(), mtime: fi.ModTime()}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st != nil {
		id.hasInode = true
		id.dev = uint64(st.Dev)
		id.ino = uint64(st.Ino)
	}
	return id
}

// New records the identity of path. A nil stat uses os.Stat.
func New(path string, stat func(string) (os.FileInfo, error)) (*Watch, error) {
	if stat == nil {
		stat = os.Stat
	}
	fi, err := stat(path)
	if err != nil {
		return nil, fmt.Errorf("binstale: stat %s: %w; check that the mill binary exists", path, err)
	}
	return &Watch{path: path, stat: stat, id: identify(fi)}, nil
}

// Changed stats the path again. A missing file is not a change, because a
// rebuild may remove it briefly. Any other stat error is returned.
func (w *Watch) Changed() (reason string, changed bool, err error) {
	fi, err := w.stat(w.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("binstale: stat %s: %w", w.path, err)
	}
	cur := identify(fi)
	if cur.hasInode != w.id.hasInode || cur.dev != w.id.dev || cur.ino != w.id.ino ||
		cur.size != w.id.size || !cur.mtime.Equal(w.id.mtime) {
		return fmt.Sprintf("the mill binary %s was replaced at %s", w.path, cur.mtime.Format(time.RFC3339)), true, nil
	}
	return "", false, nil
}
