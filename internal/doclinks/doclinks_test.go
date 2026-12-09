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
	files := []string{"../../README.md", "../../AUDIT.md", "../../CLAUDE.md"}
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

func TestReadmeIsAShortQuickStartThatLinksTheGuides(t *testing.T) {
	data, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	if n := strings.Count(body, "\n"); n > 160 {
		t.Errorf("README.md has %d lines; keep it at most 160 and move details to docs/GUIDE.md or docs/REFERENCE.md", n)
	}
	for _, want := range []string{
		"A deterministic harness that turns a goal into a graph of tasks",
		"## Requirements", "## Install and build", "## Quick start",
		"mill init", "mill doctor", "mill plan approve", "mill run", "mill review approve", "mill sync",
		"(docs/GUIDE.md)", "(docs/REFERENCE.md)", "(docs/CONFIG.md)",
		"(docs/REQUIREMENTS.md)", "(docs/MILESTONES.md)", "(docs/PROGRESS.md)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("README.md lacks %q", want)
		}
	}
}

func TestGuideAndReferenceKeepTheMovedSections(t *testing.T) {
	for file, headings := range map[string][]string{
		"../../docs/GUIDE.md": {
			"## Build and test", "## Plans and goals", "## Models", "## Runners",
			"## Goal workflow: from plan to verified branches", "## Reviewing, publishing and syncing",
			"## Keeping branches mergeable: `mill keep`", "## TUI", "## Needs you: `mill needs`", "## Hosts",
		},
		"../../docs/REFERENCE.md": {
			"## Test reports", "## Toolchain profiles", "## Publish hooks", "## CI status",
			"## Versioned JSON documents", "## Event stream: `mill events`",
		},
	} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range headings {
			if !strings.Contains(string(data), "\n"+h+"\n") {
				t.Errorf("%s lacks the heading %q", file, h)
			}
		}
	}
}
