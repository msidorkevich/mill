package repotest

import (
	"fmt"
	"strings"
	"testing"
)

// guideSavedPatchesProblems reports each phrase that the GUIDE text lacks: the flaky-fix goals that
// start first, the saved uncommitted changes and their reset worktree, and the uncounted attempts
// with the repeat rule. It also reports the advice to commit or discard changes before a requeue
// or restack, which saved patches make unnecessary.
func guideSavedPatchesProblems(body string) []string {
	var problems []string
	for _, want := range []string{
		// Scheduling: a flaky-fix goal's tasks start first.
		"The tasks of a flaky-fix goal that other tasks are\nheld for (a task blocked by a flaky gate",
		"ahead of every other ready task",
		// Saved uncommitted changes: the patch path, the reset, the event, the task show line and the prompt.
		"### Saved uncommitted changes",
		"`.mill/runs/<task>/a<N>/uncommitted-<k>.patch`",
		"- resets the worktree to the branch head and removes its untracked files;",
		"`worktree-saved` event",
		"`mill task show <task>`, which lists each saved patch",
		"`## Uncommitted work from attempt <n>`",
		"worktree is reset to the branch head first",
		"and the worktree is reset first",
		// Uncounted attempts and the repeat rule.
		"**Uncounted attempts.**",
		"repeats a verifier finding of an earlier attempt",
		"same\nfile after `filepath.Clean`",
		"Jaccard index of the two word sets",
		"is at least 0.5",
		"words shorter than 3 characters",
		"Gate,\nmill, ci and operator findings are ignored on both sides",
		"At most `max_attempts` attempts go uncounted per",
		"The task budget still applies",
		"not counted toward max_attempts: <reason>",
		"counted toward max_attempts: repeats an earlier",
		"`attempt <n> not counted toward max_attempts: <reason>`",
	} {
		if !strings.Contains(body, want) {
			problems = append(problems, fmt.Sprintf("docs/GUIDE.md lacks %q", want))
		}
	}
	for _, banned := range []string{"commit or discard", "commit them first", "discard them first"} {
		if strings.Contains(body, banned) {
			problems = append(problems, fmt.Sprintf("docs/GUIDE.md still says %q, but a requeue or restack saves the changes now", banned))
		}
	}
	return problems
}

func TestGuideDocumentsFlakyFixFirstSavedPatchesAndUncountedAttempts(t *testing.T) {
	for _, p := range guideSavedPatchesProblems(string(repoFile(t, "docs/GUIDE.md"))) {
		t.Error(p)
	}
}

func TestGuideSavedPatchesMissingPhraseIsReported(t *testing.T) {
	got := guideSavedPatchesProblems("### Saved uncommitted changes\n")
	want := "docs/GUIDE.md lacks \"**Uncounted attempts.**\""
	if !containsString(got, want) {
		t.Errorf("problems %q lack %q", got, want)
	}
}

func TestGuideSavedPatchesReportsCommitOrDiscardAdvice(t *testing.T) {
	got := guideSavedPatchesProblems("commit or discard them, then requeue.\n")
	want := "docs/GUIDE.md still says \"commit or discard\", but a requeue or restack saves the changes now"
	if !containsString(got, want) {
		t.Errorf("problems %q lack %q", got, want)
	}
}

// referenceEventProblems reports each phrase that the REFERENCE event section lacks: the two
// kinds, their scope and the fields of each.
func referenceEventProblems(body string) []string {
	var problems []string
	for _, want := range []string{
		"Two kinds record the uncommitted work of a task's worktree",
		"- `worktree-saved` says the task's worktree had uncommitted or untracked changes",
		"Its data: `attempt` (the\n  task's highest attempt number",
		"`reason`\n  (why it was saved, for example `interrupted` or `prepare found uncommitted changes`)",
		"`patch` (the\n  absolute path of the patch, `.../uncommitted-<k>.patch`)",
		"`files` (the changed and untracked paths in the\n  patch)",
		"`head` (the branch head the worktree was reset to)",
		"`aborted` (`merge` or `rebase` when an\n  operation left halfway was aborted first; omitted otherwise)",
		"- `attempt-uncounted` says an attempt does not count toward `max_attempts`.",
		"Its data: `attempt` (the attempt number)\n  and `reason`",
	} {
		if !strings.Contains(body, want) {
			problems = append(problems, fmt.Sprintf("docs/REFERENCE.md lacks %q", want))
		}
	}
	return problems
}

func TestReferenceDocumentsWorktreeSavedAndAttemptUncountedFields(t *testing.T) {
	for _, p := range referenceEventProblems(string(repoFile(t, "docs/REFERENCE.md"))) {
		t.Error(p)
	}
}

func TestReferenceEventProblemsReportsMissingKind(t *testing.T) {
	got := referenceEventProblems("## Event stream: `mill events`\n")
	want := "docs/REFERENCE.md lacks \"- `attempt-uncounted` says an attempt does not count toward `max_attempts`.\""
	if !containsString(got, want) {
		t.Errorf("problems %q lack %q", got, want)
	}
}

func TestDocsConfigMaxAttemptsSaysWhichAttemptsAreUncounted(t *testing.T) {
	var row string
	for _, line := range strings.Split(string(repoFile(t, "docs/CONFIG.md")), "\n") {
		if strings.HasPrefix(line, "| `max_attempts`") {
			row = line
		}
	}
	if !strings.Contains(row, "does not count") || !strings.Contains(row, "at most this many such attempts go uncounted per run") {
		t.Errorf("max_attempts row %q does not say which attempts go uncounted", row)
	}
}

// progressTickProblems reports each finding of ids that is not ticked in PROGRESS with a Done note.
func progressTickProblems(body string, ids ...string) []string {
	var problems []string
	for _, id := range ids {
		head := "- [x] Finding " + id + ":"
		i := strings.Index(body, head)
		if i < 0 {
			problems = append(problems, fmt.Sprintf("docs/PROGRESS.md does not tick finding %s", id))
			continue
		}
		entry := body[i:]
		if end := strings.Index(entry[1:], "\n- ["); end >= 0 {
			entry = entry[:end+1]
		}
		if !strings.Contains(entry, "\n  Done (") {
			problems = append(problems, fmt.Sprintf("docs/PROGRESS.md finding %s is ticked without a Done note", id))
		}
	}
	return problems
}

func TestDocsProgressTicksFindings202215222WithDoneNotes(t *testing.T) {
	for _, p := range progressTickProblems(string(repoFile(t, "docs/PROGRESS.md")), "202", "215", "222") {
		t.Error(p)
	}
}

func TestDocsProgressTickWithoutDoneNoteIsReported(t *testing.T) {
	got := progressTickProblems("- [x] Finding 202: text\n- [ ] Finding 215: open\n", "202", "215")
	if len(got) != 2 {
		t.Errorf("problems %q, want one for a tick without a Done note and one for an open finding", got)
	}
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
