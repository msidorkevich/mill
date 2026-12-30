package repotest

import (
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/doclinks"
)

func TestRepositoryDocLinks(t *testing.T) {
	files := []string{"README.md", "AUDIT.md", "CLAUDE.md"}
	more, err := fs.Glob(repoFS, "docs/*.md")
	if err != nil {
		t.Fatal(err)
	}
	if len(more) == 0 {
		t.Fatal("found no docs/*.md in the embedded repository: nothing would be checked")
	}
	files = append(files, more...)
	for _, f := range files {
		probs, err := doclinks.CheckFS(repoFS, f)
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
	for _, p := range readmeProblems(string(repoFile(t, "README.md"))) {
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
		"docs/GUIDE.md": {
			"## Build and test", "## Plans and goals", "## Models", "## Runners",
			"## Goal workflow: from plan to verified branches", "## Reviewing, publishing and syncing",
			"## Keeping branches mergeable: `mill keep`", "## TUI", "## Needs you: `mill needs`", "## Hosts",
		},
		"docs/REFERENCE.md": {
			"## Test reports", "## Toolchain profiles", "## Publish hooks", "## CI status",
			"## Versioned JSON documents", "## Event stream: `mill events`",
		},
	} {
		for _, p := range headingProblems(file, string(repoFile(t, file)), headings) {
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

// scopedGateProblems reports each phrase of want that body lacks, and each phrase of banned that body
// holds, so a sentence that claims the gate always lints the workflows fails the check.
func scopedGateProblems(file, body string, want, banned []string) []string {
	flat := flatText(body)
	var problems []string
	for _, w := range want {
		if !strings.Contains(flat, w) {
			problems = append(problems, fmt.Sprintf("%s lacks %q", file, w))
		}
	}
	for _, b := range banned {
		if strings.Contains(flat, b) {
			problems = append(problems, fmt.Sprintf("%s still says %q", file, b))
		}
	}
	return problems
}

// guideScopedGateWant and guideScopedGateBanned are the GUIDE phrases of the scoped gate of mill
// itself: when each step runs or is skipped, which packages vet covers, and the step durations.
var guideScopedGateWant = []string{
	"`make check` is the gate: gofmt, `go vet`, a darwin vet, the workflow lint and `go test`, in that order.",
	"Each step prints its duration, for example `vet: 41s`",
	"`make ci` runs every step on everything, and every test with `-tags e2e` as well",
	"`make check` lints every `*.yml` and `*.yaml` file of `.github/workflows` with",
	"only when the change touches `.github/workflows/`, `scripts/lint-workflows.sh`",
	"`lint-workflows skipped: no change to .github/workflows/, scripts/lint-workflows.sh or the Makefile`",
	"`make ci` always lints.",
	"The rules live in `scripts/gate-steps.sh`",
	"the gate skips fmt, `vet` and `vet-darwin`",
	"`vet` and `vet-darwin` vet the packages `scripts/gate-pkgs.sh` selects, the same ones `make test` tests, or `./...`",
	"`./internal/repotest` and the contract tests.",
}

var guideScopedGateBanned = []string{
	"`make check` and `make ci` lint every",
	"`make check` is the gate: gofmt, `go vet`, `go test` of every package",
}

// referenceScopedGateWant and referenceScopedGateBanned are the REFERENCE phrases of mill's own
// make check: the workflow lint is not always run, and the vet packages follow gate-pkgs.sh.
var referenceScopedGateWant = []string{
	"its fmt, vet and workflow lint steps are skipped when the change cannot",
	"The gate's `vet` and `vet-darwin`",
	"steps vet the same packages.",
	"when the change touches `.github/workflows/` (the gate skips the lint for any other change;",
	"CI runs `make ci`, which always lints.",
}

var referenceScopedGateBanned = []string{
	"The workflow lint of `make check` catches such a file before it is pushed (see",
}

func TestGuideDocumentsTheScopedGate(t *testing.T) {
	for _, p := range scopedGateProblems("docs/GUIDE.md", string(repoFile(t, "docs/GUIDE.md")), guideScopedGateWant, guideScopedGateBanned) {
		t.Error(p)
	}
}

func TestReferenceDocumentsTheScopedGate(t *testing.T) {
	for _, p := range scopedGateProblems("docs/REFERENCE.md", string(repoFile(t, "docs/REFERENCE.md")), referenceScopedGateWant, referenceScopedGateBanned) {
		t.Error(p)
	}
}

func TestScopedGateProblemsReportsMissingAndStaleText(t *testing.T) {
	got := scopedGateProblems("GUIDE.md", "`make check` and `make ci` lint every file.\n", []string{"`make ci` always lints."}, []string{"`make check` and `make ci` lint every"})
	want := []string{"GUIDE.md lacks \"`make ci` always lints.\"", "GUIDE.md still says \"`make check` and `make ci` lint every\""}
	if !slices.Equal(got, want) {
		t.Errorf("problems = %q, want %q", got, want)
	}
}
