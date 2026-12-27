// Package overlap tells whether two branches touch the same files or packages. A Go package is
// its directory. Docs-only paths (*.md and docs/) never count.
package overlap

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/msidorkevich/mill/internal/gitx"
)

// Paths lists, sorted, the paths that change between base and head.
func Paths(ctx context.Context, dir, base, head string) ([]string, error) {
	paths, err := gitx.ChangedPaths(ctx, dir, base, head)
	if err != nil {
		return nil, fmt.Errorf("list the paths changed between %s and %s: %w; check that both commits exist in %s", base, head, err, dir)
	}
	return paths, nil
}

// Shared returns, sorted, the files that both a and b change and the directories in which both
// sides change files. Docs-only paths are ignored; an empty side shares nothing.
func Shared(a, b []string) []string {
	filesA, dirsA := index(a)
	filesB, dirsB := index(b)
	var shared []string
	for f := range filesA {
		if filesB[f] {
			shared = append(shared, f)
		}
	}
	for d := range dirsA {
		if dirsB[d] {
			shared = append(shared, d)
		}
	}
	sort.Strings(shared)
	return shared
}

// index returns the set of code files in paths and the set of their directories.
func index(paths []string) (map[string]bool, map[string]bool) {
	files := map[string]bool{}
	dirs := map[string]bool{}
	for _, p := range paths {
		if docsPath(p) {
			continue
		}
		files[p] = true
		dirs[path.Dir(p)] = true
	}
	return files, dirs
}

func docsPath(p string) bool {
	return strings.HasSuffix(p, ".md") || strings.HasPrefix(p, "docs/")
}
