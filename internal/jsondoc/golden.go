package jsondoc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// changedMessage tells a developer what to do when a pinned field set changes.
const changedMessage = "JSON document field set changed: a changed field set needs a new @2 schema (keep @1 as is), " +
	"or, if the change is intentional and compatible, regenerate with go test -run TestJSONDocumentFields -update"

// CompareGolden compares lines with golden, the golden content embedded by the caller, and
// names path, the golden file's source path, in its messages. With update it writes lines to
// path instead and does not compare; without it, it never writes and fails the test with a
// diff on a mismatch. A nil golden means the golden file is missing.
func CompareGolden(t testing.TB, path string, golden []byte, lines []string, update bool) {
	t.Helper()
	got := strings.Join(lines, "\n") + "\n"
	if update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("create the directory of golden file %s: %v", path, err)
			return
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatalf("write golden file %s: %v", path, err)
		}
		return
	}
	if golden == nil {
		t.Errorf("golden file %s is missing\n%s", path, changedMessage)
		return
	}
	want := string(golden)
	if got == want {
		return
	}
	t.Errorf("%s does not match (- golden, + current):\n%s\n%s", path, diff(splitLines(want), lines), changedMessage)
}

func splitLines(s string) []string {
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// diff lists the lines only in want with "-" and the lines only in got with "+".
func diff(want, got []string) string {
	count := map[string]int{}
	for _, l := range got {
		count[l]++
	}
	var b strings.Builder
	for _, l := range want {
		if count[l] > 0 {
			count[l]--
			continue
		}
		b.WriteString("- " + l + "\n")
	}
	have := map[string]int{}
	for _, l := range want {
		have[l]++
	}
	for _, l := range got {
		if have[l] > 0 {
			have[l]--
			continue
		}
		b.WriteString("+ " + l + "\n")
	}
	if b.Len() == 0 {
		return "(same lines, different order or line endings)"
	}
	return strings.TrimSuffix(b.String(), "\n")
}
