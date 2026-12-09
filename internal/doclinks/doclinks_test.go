package doclinks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func check(t *testing.T, body string) []Problem {
	t.Helper()
	dir := t.TempDir()
	write(t, dir, "other.md", "# Other\n\n## Same\n\n## Same\n")
	p := write(t, dir, "a.md", body)
	probs, err := CheckFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return probs
}

func TestExistingLinksAndAnchorsPass(t *testing.T) {
	probs := check(t, "# Title Here!\n\n[a](other.md) [b](other.md#other) [c](#title-here) [d](https://x.invalid/nope)\n")
	if len(probs) != 0 {
		t.Fatalf("unexpected problems: %v", probs)
	}
}

func TestMissingFileReported(t *testing.T) {
	probs := check(t, "x\n[a](nope.md)\n")
	if len(probs) != 1 || probs[0].Line != 2 || probs[0].Target != "nope.md" {
		t.Fatalf("got %v", probs)
	}
}

func TestMissingAnchorReported(t *testing.T) {
	probs := check(t, "[a](other.md#nothing) [b](#gone)\n")
	if len(probs) != 2 || !strings.Contains(probs[0].Reason, "anchor") {
		t.Fatalf("got %v", probs)
	}
}

func TestDuplicateHeadingSlugsGetSuffix(t *testing.T) {
	probs := check(t, "[a](other.md#same) [b](other.md#same-1) [c](other.md#same-2)\n")
	if len(probs) != 1 || probs[0].Target != "other.md#same-2" {
		t.Fatalf("got %v", probs)
	}
}

func TestLinksInCodeFenceIgnored(t *testing.T) {
	probs := check(t, "```\n[a](missing.md)\n# not-a-heading\n```\n[b](#not-a-heading)\n")
	if len(probs) != 1 || probs[0].Target != "#not-a-heading" {
		t.Fatalf("got %v", probs)
	}
}

func TestRepositoryDocLinks(t *testing.T) {
	files := []string{"../../README.md"}
	more, err := filepath.Glob("../../docs/*.md")
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, more...)
	for _, f := range files {
		probs, err := CheckFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range probs {
			t.Errorf("%s:%d: link %q: %s", p.File, p.Line, p.Target, p.Reason)
		}
	}
}
