package repotest

import (
	"fmt"
	"strings"
	"testing"
)

// flatText joins the words of body with single spaces, so a phrase that the Markdown wraps over two
// lines still matches.
func flatText(body string) string {
	return strings.Join(strings.Fields(body), " ")
}

// referenceCIProblems reports each phrase that the REFERENCE CI status text lacks: when a ci-status
// record is stored, the log excerpt rules, and the base-status checks that count.
func referenceCIProblems(body string) []string {
	flat := flatText(body)
	var problems []string
	for _, want := range []string{
		// The status hook: when a ci-status record is stored.
		"mill stores a new `ci-status` record when the head, the overall `state`, `mergeable`, `draft`, or the checks change",
		"when any check's `cancelled` mark changes",
		"A change of only a `url`, a `summary` or a `log` is not recorded",
		"a no-runner cancellation is seen even while the overall state stays `pending`",
		// The log excerpt: SGR stripping and the always-kept naming line.
		"The bundled GitHub hook removes ANSI colour escapes (SGR) from the log",
		"The naming line of every failing test (`--- FAIL: <Test>` or `=== FAIL: <pkg> <Test>`) is always kept within the 4096 bytes",
		"`...` stands where lines of a block were dropped",
		// The base-status event: only PR-gating checks count.
		"Only the checks that gate a PR count toward the base state",
		"The bundled GitHub hook leaves out the check runs of workflow runs triggered by `schedule` or `workflow_dispatch` (for example the nightly `flaky` workflow)",
		"so their failures do not make the base red or hold tasks",
		"A check that the hook cannot match to a workflow run still counts.",
		"A hook that implements it reports only the required checks, the ones that gate a PR",
	} {
		if !strings.Contains(flat, want) {
			problems = append(problems, fmt.Sprintf("docs/REFERENCE.md lacks %q", want))
		}
	}
	return problems
}

func TestReferenceDocumentsCIRecordingLogExcerptAndBaseChecks(t *testing.T) {
	for _, p := range referenceCIProblems(string(repoFile(t, "docs/REFERENCE.md"))) {
		t.Error(p)
	}
}

func TestReferenceCIProblemsReportsMissingRecordRule(t *testing.T) {
	got := referenceCIProblems("## CI status\n\nmill stores a new ci-status record.\n")
	want := "docs/REFERENCE.md lacks \"mill stores a new `ci-status` record when the head, the overall `state`, `mergeable`, `draft`, or the checks change\""
	if !containsString(got, want) {
		t.Errorf("problems %q lack %q", got, want)
	}
}

// guideBaseCIProblems reports each phrase that the GUIDE base branch CI and no-runner text lacks.
func guideBaseCIProblems(body string) []string {
	flat := flatText(body)
	var problems []string
	for _, want := range []string{
		// Base branch CI: scheduled and dispatched runs do not count.
		"Only the checks that gate a PR count toward the base state",
		"scheduled and manually dispatched workflow runs (for example the nightly `flaky` workflow) do not make the base red or hold tasks",
		// No-runner cancellation: seen while the overall state stays pending.
		"The keeper sees such a cancellation even while the head's overall CI state stays pending",
	} {
		if !strings.Contains(flat, want) {
			problems = append(problems, fmt.Sprintf("docs/GUIDE.md lacks %q", want))
		}
	}
	return problems
}

func TestGuideDocumentsBaseChecksAndNoRunnerPendingState(t *testing.T) {
	for _, p := range guideBaseCIProblems(string(repoFile(t, "docs/GUIDE.md"))) {
		t.Error(p)
	}
}

func TestGuideBaseCIProblemsReportsMissingBaseRule(t *testing.T) {
	got := guideBaseCIProblems("**Base branch CI.** With a `status` hook, the keeper watches the CI.\n")
	want := "docs/GUIDE.md lacks \"Only the checks that gate a PR count toward the base state\""
	if !containsString(got, want) {
		t.Errorf("problems %q lack %q", got, want)
	}
}
