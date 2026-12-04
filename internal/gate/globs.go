package gate

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// globMatch reports whether the slash-separated relative path name matches pattern. In a
// pattern, * and ? match within one path segment (as in path.Match) and a segment that is
// exactly ** matches zero or more segments.
func globMatch(pattern, name string) bool {
	return globMatchSegs(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

func globMatchSegs(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// Collapse repeated ** and try every number of skipped segments.
			for len(pat) > 0 && pat[0] == "**" {
				pat = pat[1:]
			}
			if len(pat) == 0 {
				return true
			}
			for i := 0; i <= len(segs); i++ {
				if globMatchSegs(pat, segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		if ok, err := path.Match(pat[0], segs[0]); err != nil || !ok {
			return false
		}
		pat, segs = pat[1:], segs[1:]
	}
	return len(segs) == 0
}

// globFiles walks dir, skipping .git, and returns the worktree-relative slash paths of the
// regular files that match one of globs and were modified at or after since, sorted. A
// directory that cannot be read is skipped with a note.
func globFiles(dir string, globs []string, since time.Time) (files, notes []string) {
	var pats []string
	for _, g := range globs {
		if g = strings.TrimSpace(g); g != "" {
			pats = append(pats, strings.TrimPrefix(filepath.ToSlash(g), "./"))
		}
	}
	if len(pats) == 0 {
		return nil, nil
	}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == dir {
				return err
			}
			notes = append(notes, fmt.Sprintf("test_reports: %v; skipped", err))
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" && p != dir {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		matched := false
		for _, pt := range pats {
			if globMatch(pt, rel) {
				matched = true
				break
			}
		}
		if !matched {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				notes = append(notes, fmt.Sprintf("report %s: %v; ignored", rel, err))
			}
			return nil
		}
		if info.ModTime().Before(since) {
			return nil // stale: written before the command started
		}
		files = append(files, rel)
		return nil
	})
	if err != nil {
		notes = append(notes, fmt.Sprintf("test_reports: could not walk %s: %v; ignored", dir, err))
	}
	// WalkDir visits entries in lexical order, so files is sorted.
	return files, notes
}
