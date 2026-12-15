// Package testdata embeds the recorded agent streams that the runner's tests replay: the
// fixtures below this directory, such as two_results.jsonl, claude_tail.jsonl, codex/ and
// opencode/.
//
// It is for tests only; no non-test code may import it. The fixtures are embedded instead of
// being read from disk by path because Go's test cache tracks embedded files by content, while
// files read by path are tracked by path and modification time, so a rewritten fixture or a
// worktree at another path could otherwise be served stale or not found.
package testdata

import (
	"embed"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// FS holds the fixtures. Names are slash-separated paths relative to this directory, for
// example "two_results.jsonl" or "opencode/v2.4.1-edit.jsonl".
//
//go:embed two_results.jsonl claude_tail.jsonl codex opencode
var FS embed.FS

// Copy writes a copy of the fixture name into a new file under t.TempDir() and returns the
// absolute path of that file, for code that needs a file: LastAction, LastAssistantText, usage
// files, and fake CLIs that print a fixture. It fails the test if no fixture has that name.
func Copy(t testing.TB, name string) string {
	t.Helper()
	data, err := fs.ReadFile(FS, name)
	if err != nil {
		t.Fatalf("testdata fixture %q: %v; add the file under internal/runner/testdata and embed it", name, err)
	}
	path := filepath.Join(t.TempDir(), filepath.Base(name))
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("copy testdata fixture %q: %v", name, err)
	}
	return path
}
