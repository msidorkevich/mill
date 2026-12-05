package project

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/msidorkevich/mill/internal/gitx"
)

// StorePath returns the location of the shared store. MILL_DB wins: an absolute value is used
// as given, a relative one is resolved against root. Otherwise the store is
// $XDG_DATA_HOME/mill/mill.db when XDG_DATA_HOME is absolute, else
// <home>/.local/share/mill/mill.db. An empty home means os.UserHomeDir.
func StorePath(getenv func(string) string, home, root string) (string, error) {
	if p := getenv("MILL_DB"); p != "" {
		if filepath.IsAbs(p) {
			return filepath.Clean(p), nil
		}
		if root == "" {
			return "", fmt.Errorf("MILL_DB=%q is relative and there is no repository root to resolve it against: set MILL_DB to an absolute path", p)
		}
		return filepath.Join(root, p), nil
	}
	if x := getenv("XDG_DATA_HOME"); x != "" && filepath.IsAbs(x) {
		return filepath.Join(x, "mill", "mill.db"), nil
	}
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil || h == "" {
			return "", fmt.Errorf("cannot determine the shared store path: no home directory (set MILL_DB to the database path)")
		}
		home = h
	}
	return filepath.Join(home, ".local", "share", "mill", "mill.db"), nil
}

// Repo identifies a repository: its resolved root and the URL of its configured remote.
type Repo struct {
	Root   string
	Remote string // "" when the remote does not exist
}

// RepoIdentity returns the git root of root (symlinks resolved) and the URL of the named
// remote, or "" when that remote does not exist.
func RepoIdentity(ctx context.Context, root, remote string) (Repo, error) {
	top, err := GitRootContext(ctx, root)
	if err != nil {
		return Repo{}, err
	}
	url, err := gitx.RemoteURL(ctx, top, remote)
	if err != nil {
		if strings.Contains(err.Error(), "No such remote") {
			return Repo{Root: top}, nil
		}
		return Repo{}, fmt.Errorf("read the URL of remote %q in %s: %w", remote, top, err)
	}
	return Repo{Root: top, Remote: url}, nil
}

// LegacyStore reports the legacy per-repository store (p.DB) when that file exists and is not
// the same file as storePath.
func LegacyStore(p Paths, storePath string) (string, bool) {
	li, err := os.Stat(p.DB)
	if err != nil || !li.Mode().IsRegular() {
		return "", false
	}
	if si, err := os.Stat(storePath); err == nil && os.SameFile(li, si) {
		return "", false
	}
	return p.DB, true
}
