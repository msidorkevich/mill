package repotest

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/doclinks"
)

func TestRepositoryDocLinks(t *testing.T) {
	files := []string{"../../README.md", "../../AUDIT.md", "../../CLAUDE.md"}
	more, err := filepath.Glob("../../docs/*.md")
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, more...)
	for _, f := range files {
		probs, err := doclinks.CheckFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range probs {
			t.Errorf("%s:%d: link %q: %s", p.File, p.Line, p.Target, p.Reason)
		}
	}
}

// readmeProblems checks that the README text is a short quick start that links the guides.
func readmeProblems(body string) []string {
	var problems []string
	if n := strings.Count(body, "\n"); n > 160 {
		problems = append(problems, fmt.Sprintf("README.md has %d lines; keep it at most 160 and move details to docs/GUIDE.md or docs/REFERENCE.md", n))
	}
	for _, want := range []string{
		"A deterministic harness that turns a goal into a graph of tasks",
		"## Requirements", "## Install and build", "## Quick start",
		"mill init", "mill doctor", "mill plan approve", "mill run", "mill review approve", "mill sync",
		"(docs/GUIDE.md)", "(docs/REFERENCE.md)", "(docs/CONFIG.md)",
		"(docs/REQUIREMENTS.md)", "(docs/MILESTONES.md)", "(docs/PROGRESS.md)",
	} {
		if !strings.Contains(body, want) {
			problems = append(problems, fmt.Sprintf("README.md lacks %q", want))
		}
	}
	return problems
}

// headingProblems reports each of headings that the text of file does not hold as a line.
func headingProblems(file, body string, headings []string) []string {
	var problems []string
	for _, h := range headings {
		if !strings.Contains(body, "\n"+h+"\n") {
			problems = append(problems, fmt.Sprintf("%s lacks the heading %q", file, h))
		}
	}
	return problems
}

func TestReadmeIsAShortQuickStartThatLinksTheGuides(t *testing.T) {
	data, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range readmeProblems(string(data)) {
		t.Error(p)
	}
}

func TestReadmeTooLongIsReported(t *testing.T) {
	got := readmeProblems(strings.Repeat("line\n", 161))
	want := "README.md has 161 lines; keep it at most 160 and move details to docs/GUIDE.md or docs/REFERENCE.md"
	if !slices.Contains(got, want) {
		t.Errorf("problems %q lack %q", got, want)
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
		for _, p := range headingProblems(file, string(data), headings) {
			t.Error(p)
		}
	}
}

func TestGuideAndReferenceMissingHeadingIsReported(t *testing.T) {
	got := headingProblems("GUIDE.md", "# Guide\n\n## Models\n\n### Runners\n", []string{"## Models", "## Runners"})
	want := []string{`GUIDE.md lacks the heading "## Runners"`}
	if !slices.Equal(got, want) {
		t.Errorf("problems = %q, want %q", got, want)
	}
}
