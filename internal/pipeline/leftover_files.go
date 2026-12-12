package pipeline

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// treeChange is one entry of the diff between two trees. old and path differ only for a
// rename. A mode or blob is all zeros on the side where the file does not exist.
type treeChange struct {
	oldMode, mode string
	oldBlob, blob string
	status        byte // git's status letter: A, M, R, T, D
	old, path     string
}

// leftoverFiles returns a finding for each file added or changed between startSHA and head
// that must not be committed: one with conflict markers its version at startSHA did not have,
// or a new one named like the backup or reject file of a tool (see leftoverName) that the
// task does not name. Only regular files count: deleted files, symlinks and submodules never
// do.
func leftoverFiles(ctx context.Context, t store.Task, dir, startSHA, head string) ([]prompt.Finding, error) {
	all, err := treeChanges(ctx, dir, startSHA, head)
	if err != nil {
		return nil, fmt.Errorf("list the files changed since %s to look for leftovers: %w", strx.ShortN(startSHA, 10), err)
	}
	var changes []treeChange
	for _, c := range all {
		if regularMode(c.mode) {
			changes = append(changes, c)
		}
	}
	marked, err := newlyMarked(ctx, dir, changes)
	if err != nil {
		return nil, err
	}
	var tracked map[string]bool // read for the first file that needs it
	var findings []prompt.Finding
	for _, c := range changes {
		leftover := false
		if c.added() && !namedInTask(t, c.path) {
			base, byName := leftoverName(c.path)
			if leftover = byName; base != "" {
				if tracked == nil {
					if tracked, err = trackedFiles(ctx, dir, startSHA, head); err != nil {
						return nil, err
					}
				}
				leftover = tracked[base]
			}
		}
		switch {
		case leftover:
			findings = append(findings, prompt.Finding{Source: "mill", File: c.path, Issue: "a leftover backup or reject file was committed; delete the file"})
		case marked[c.path]:
			findings = append(findings, prompt.Finding{Source: "mill", File: c.path, Issue: "the file has conflict markers; resolve the markers"})
		}
	}
	return findings, nil
}

// added reports whether the change puts a new file at path. A file moved to another
// directory under its own name is not new.
func (c treeChange) added() bool {
	return c.status == 'A' || (c.status == 'R' && path.Base(c.old) != path.Base(c.path))
}

// regularMode reports whether a git file mode is that of a regular file.
func regularMode(mode string) bool { return strings.HasPrefix(mode, "100") }

// leftoverName reports whether the name of file f alone makes it a leftover (.orig, .rej).
// For a name that is one only beside the file it was copied from (f-e, f~), base is the path
// of that file.
func leftoverName(f string) (base string, leftover bool) {
	if strings.HasSuffix(f, ".orig") || strings.HasSuffix(f, ".rej") {
		return "", true
	}
	for _, sfx := range []string{"-e", "~"} {
		if b, ok := strings.CutSuffix(f, sfx); ok {
			return b, false
		}
	}
	return "", false
}

// namedInTask reports whether t names the file f: as an entry of its owns, or as a whole path
// in its spec or acceptance text.
func namedInTask(t store.Task, f string) bool {
	if slices.Contains(t.Owns, f) || namesPath(t.Spec.Spec, f) {
		return true
	}
	return slices.ContainsFunc(t.Acceptance, func(a string) bool { return namesPath(a, f) })
}

// namesPath reports whether text holds the path f as a whole, not as part of a longer path or
// of a glob. A leading "./" and the full stop of a sentence are not part of a path.
func namesPath(text, f string) bool {
	for at := 0; ; at++ {
		i := strings.Index(text[at:], f)
		if i < 0 {
			return false
		}
		at += i
		before, _ := utf8.DecodeLastRuneInString(strings.TrimSuffix(text[:at], "./"))
		rest := text[at+len(f):]
		after, _ := utf8.DecodeRuneInString(strings.TrimLeft(rest, "."))
		if !pathRune(before, "*]}") && !pathRune(after, "*[{") {
			return true
		}
	}
}

// pathRune reports whether r next to a path makes it part of a longer path, or of a glob when
// it is one of wild.
func pathRune(r rune, wild string) bool {
	if r == utf8.RuneError { // no rune: the text's start or end
		return false
	}
	return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("_-./~"+wild, r)
}

// treeChanges lists the differences between the trees of from and to, with renames detected.
func treeChanges(ctx context.Context, dir, from, to string) ([]treeChange, error) {
	out, err := gitx.Run(ctx, dir, "diff-tree", "-r", "-z", "-M", "--raw", "--full-index", from, to, "--")
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	var changes []treeChange
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	for len(fields) > 0 {
		// :<old mode> <mode> <old blob> <blob> <status>, then the path, or both for a rename.
		meta := strings.Fields(strings.TrimPrefix(fields[0], ":"))
		if len(meta) != 5 || len(fields) < 2 {
			return nil, fmt.Errorf("cannot parse the git diff-tree entry %q", fields[0])
		}
		c := treeChange{oldMode: meta[0], mode: meta[1], oldBlob: meta[2], blob: meta[3], status: meta[4][0], old: fields[1], path: fields[1]}
		n := 2
		if c.status == 'R' {
			if len(fields) < 3 {
				return nil, fmt.Errorf("the git diff-tree entry %q has no new path", fields[0])
			}
			c.path, n = fields[2], 3
		}
		changes = append(changes, c)
		fields = fields[n:]
	}
	return changes, nil
}

// trackedFiles returns every path in the trees of revs.
func trackedFiles(ctx context.Context, dir string, revs ...string) (map[string]bool, error) {
	files := map[string]bool{}
	for _, rev := range revs {
		// Not --name-only: gitx.Run trims the leading spaces of its output, here of a path.
		out, err := gitx.Run(ctx, dir, "ls-tree", "-r", "-z", "--full-tree", rev)
		if err != nil {
			return nil, fmt.Errorf("list the files of %s to look for leftovers: %w", strx.ShortN(rev, 10), err)
		}
		for _, e := range strings.Split(out, "\x00") {
			if _, f, ok := strings.Cut(e, "\t"); ok {
				files[f] = true
			}
		}
	}
	return files, nil
}

// newlyMarked returns the paths of changes whose file has conflict markers that its old
// version did not have.
func newlyMarked(ctx context.Context, dir string, changes []treeChange) (map[string]bool, error) {
	var blobs []string
	for _, c := range changes {
		blobs = append(blobs, c.blob)
	}
	now, err := markedBlobs(ctx, dir, blobs)
	if err != nil {
		return nil, err
	}
	var old []string
	for _, c := range changes {
		if now[c.blob] && regularMode(c.oldMode) {
			old = append(old, c.oldBlob)
		}
	}
	before, err := markedBlobs(ctx, dir, old)
	if err != nil {
		return nil, err
	}
	marked := map[string]bool{}
	for _, c := range changes {
		if now[c.blob] && !(regularMode(c.oldMode) && before[c.oldBlob]) {
			marked[c.path] = true
		}
	}
	return marked, nil
}

// markedBlobs returns which of blobs hold conflict markers.
func markedBlobs(ctx context.Context, dir string, blobs []string) (_ map[string]bool, err error) {
	marked := map[string]bool{}
	if len(blobs) == 0 {
		return marked, nil
	}
	out, err := gitx.RunInput(ctx, dir, strings.Join(blobs, "\n")+"\n", "cat-file", "--batch")
	if err != nil {
		return nil, fmt.Errorf("read the changed files to look for conflict markers: %w", err)
	}
	tmp, err := os.MkdirTemp("", "mill-markers-")
	if err != nil {
		return nil, fmt.Errorf("make a directory to look for conflict markers: %w", err)
	}
	defer func() {
		if rerr := os.RemoveAll(tmp); rerr != nil && err == nil {
			err = fmt.Errorf("remove the directory used to look for conflict markers: %w", rerr)
		}
	}()
	for _, blob := range blobs {
		// Each blob is "<blob> blob <size>\n<content>\n". gitx.Run trims the spaces that end
		// the output, so the last content may be shorter; no marker depends on them.
		header, rest, _ := strings.Cut(out, "\n")
		meta := strings.Fields(header)
		if len(meta) != 3 || meta[0] != blob || meta[1] != "blob" {
			return nil, fmt.Errorf("read file %s to look for conflict markers: git cat-file answered %q", blob, header)
		}
		size, err := strconv.Atoi(meta[2])
		if err != nil {
			return nil, fmt.Errorf("read file %s to look for conflict markers: git cat-file answered %q", blob, header)
		}
		content := rest[:min(size, len(rest))]
		out = rest[min(size+1, len(rest)):]
		if err := writeFile(filepath.Join(tmp, blob), content); err != nil {
			return nil, fmt.Errorf("write file %s to look for conflict markers: %w", blob, err)
		}
	}
	names, err := gitx.HasConflictMarkers(ctx, tmp, blobs)
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		marked[n] = true
	}
	return marked, nil
}
