package prompt

import (
	"strings"
	"testing"
)

const savedPatchHeading = "## Uncommitted work from attempt 2"

var savedPatchDiff = "diff --git a/parser.go b/parser.go\n--- a/parser.go\n+++ b/parser.go\n@@ -1 +1 @@\n-old\n+new\n"

func TestSavedPatchSectionNamesAttemptFilesAndDiff(t *testing.T) {
	t.Parallel()
	p := Implementer(ImplementerInput{
		Task: task, Attempt: 3, MaxAttempts: 3,
		SavedPatch: &SavedPatch{Attempt: 2, Files: []string{"parser.go", "parser_test.go"}, Content: savedPatchDiff},
	})
	assertOrder(t, p, savedPatchHeading, "Attempt 2 ended without committing.", "reset the worktree to the branch head", "- parser.go\n- parser_test.go", "```diff\n"+savedPatchDiff+"```", "## Rules")
	if strings.Contains(p, "was cut off") {
		t.Errorf("untruncated patch: prompt says it was cut off")
	}
}

func TestSavedPatchSectionOffersReuseOrIgnore(t *testing.T) {
	t.Parallel()
	p := Implementer(ImplementerInput{
		Task: task, Attempt: 3, MaxAttempts: 3,
		SavedPatch: &SavedPatch{Attempt: 2, Files: []string{"parser.go"}, Content: savedPatchDiff},
	})
	assertOrder(t, p, savedPatchHeading, "`git apply`", "or ignore it.")
}

func TestSavedPatchTruncatedSaysCutOffAndListsFiles(t *testing.T) {
	t.Parallel()
	p := Implementer(ImplementerInput{
		Task: task, Attempt: 3, MaxAttempts: 3,
		SavedPatch: &SavedPatch{Attempt: 2, Files: []string{"big.txt", "parser.go"}, Content: savedPatchDiff, Truncated: true},
	})
	assertOrder(t, p, savedPatchHeading, "- big.txt\n- parser.go", "The patch was cut off at 64 KiB.", "recreate the rest from the file list", "```diff\n"+savedPatchDiff)
}

func TestSavedPatchLimitIs64KiB(t *testing.T) {
	t.Parallel()
	if SavedPatchLimit != 64*1024 {
		t.Errorf("SavedPatchLimit = %d, want %d", SavedPatchLimit, 64*1024)
	}
}

func TestNoSavedPatchLeavesPromptUnchanged(t *testing.T) {
	t.Parallel()
	in := ImplementerInput{Task: task, Attempt: 3, MaxAttempts: 3, Findings: []Finding{{Source: "gate", Issue: "tests fail"}}, PreviousNotes: "notes"}
	without := Implementer(in)
	in.SavedPatch = nil
	if got := Implementer(in); got != without {
		t.Errorf("nil SavedPatch changed the prompt")
	}
	if strings.Contains(without, "Uncommitted work") || strings.Contains(without, "git apply") {
		t.Errorf("prompt without SavedPatch has the saved patch section")
	}
}

func TestSavedPatchSectionFollowsFindings(t *testing.T) {
	t.Parallel()
	p := Implementer(ImplementerInput{
		Task: task, Attempt: 3, MaxAttempts: 3,
		Findings:   []Finding{{Source: "gate", Issue: "tests fail"}},
		SavedPatch: &SavedPatch{Attempt: 2, Files: []string{"parser.go"}, Content: savedPatchDiff},
	})
	assertOrder(t, p, "## Findings from the previous attempt", "tests fail", savedPatchHeading)
}
