package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// writeTextStream writes the lines to a stream file in a temporary directory.
func writeTextStream(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLastAssistantTextReadsClaudeAndOpencodeStreams(t *testing.T) {
	cases := map[string]string{
		filepath.Join("testdata", "claude_tail.jsonl"):               "The cause: the parser drops the last line. Next I add a test — then the fix.",
		filepath.Join("testdata", "opencode", "v2.4.1-verify.jsonl"): `{"verdict":"pass","summary":"a.txt contains exactly the required lines \"hello\" and \"world\".","findings":[]}`,
		filepath.Join("testdata", "opencode", "v2.4.1-denied.jsonl"): "{\"summary\": \"The command `rm a.txt` could not be run: the shell tool call was rejected by the permission system (Permission denied: shell), so no file was deleted.\", \"files_changed\": []}",
	}
	for path, want := range cases {
		if got := LastAssistantText(path, 4096); got != want {
			t.Errorf("%s: text %q, want %q", path, got, want)
		}
	}
}

func TestLastAssistantTextKeepsTheEndWithinTheLimit(t *testing.T) {
	long := "start " + strings.Repeat("x", 5000) + " end"
	want := long[len(long)-4096:]
	for name, line := range map[string]string{
		"claude":   `{"type":"assistant","message":{"content":[{"type":"text","text":"` + long + `"}]}}`,
		"opencode": `{"type":"text","part":{"type":"text","text":"` + long + `"}}`,
	} {
		if got := LastAssistantText(writeTextStream(t, line), 4096); got != want {
			t.Errorf("%s: %d bytes, want the last 4096", name, len(got))
		}
	}
}

func TestLastAssistantTextCutsAtRuneBoundary(t *testing.T) {
	path := writeTextStream(t, `{"type":"assistant","message":{"content":[{"type":"text","text":"ab€cd"}]}}`)
	got := LastAssistantText(path, 4) // the limit falls inside the 3-byte rune
	if got != "cd" || !utf8.ValidString(got) {
		t.Errorf("text %q, want %q", got, "cd")
	}
}

func TestLastAssistantTextWithoutTextOrFileIsEmpty(t *testing.T) {
	if got := LastAssistantText(filepath.Join(t.TempDir(), "missing.jsonl"), 100); got != "" {
		t.Errorf("missing file: %q", got)
	}
	if got := LastAssistantText(t.TempDir(), 100); got != "" {
		t.Errorf("unreadable file: %q", got)
	}
	path := writeTextStream(t, `{"type":"system","subtype":"init"}`, `not json`)
	if got := LastAssistantText(path, 100); got != "" {
		t.Errorf("no text: %q", got)
	}
}
