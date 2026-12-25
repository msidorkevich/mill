package prompt

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/taskspec"
)

const ciFixOwnedRule = "never make it in a file another task of the goal owns, "

var ciFixTask = taskspec.Spec{
	ID:         "g1/a",
	Title:      "A",
	Kind:       "implement",
	Spec:       "Do A.",
	Acceptance: []string{"A is done"},
	Owns:       []string{"a.go"},
}

var ciFixSiblings = []SiblingTask{{ID: "g1/b", Title: "B", Owns: []string{"b.go"}}}

var ciFixRequests = []Finding{
	{Source: "ci", File: "b.go", Issue: "lint fails in b.go", Commit: "0123456789abcdef"},
}

func ciFixPrompt(requests []Finding) string {
	return Implementer(ImplementerInput{
		Task:         ciFixTask,
		CheckCmd:     "make check",
		Attempt:      2,
		MaxAttempts:  3,
		Requests:     requests,
		SiblingFiles: ciFixSiblings,
	})
}

func TestCIFixPromptLetsTheFixTouchAnotherTasksFiles(t *testing.T) {
	got := ciFixPrompt(ciFixRequests)
	assertOrder(t, got,
		"## Files other tasks of this goal own\n",
		"Do not change these files, except one this task owns too. Documentation owned by another task is written by that task. A change the CI failure above needs may be made in these files too.",
		"## Requests made after planning (part of this task's scope)\n",
		"- [ci] b.go: lint fails in b.go",
		"Changes the CI failure above needs may touch any file, including files another task of this goal owns; this wins over the rules about owned files.",
		"## Rules",
		"except a change a CI failure listed above needs, ",
	)
}

func TestCIFixPromptRuleExcusesOnlyTheCIChange(t *testing.T) {
	got := ciFixPrompt(ciFixRequests)
	rule := got[strings.Index(got, "## Rules"):]
	if !strings.Contains(rule, ciFixOwnedRule+"except a change a CI failure listed above needs") {
		t.Fatalf("rules lack the CI exception:\n%s", rule)
	}
	// Every sentence that forbids touching another task's files must carry the CI exception.
	for _, s := range strings.Split(got, "\n") {
		if strings.Contains(s, "another task of the goal owns") && !strings.Contains(s, "except a change a CI failure listed above needs") {
			t.Errorf("line forbids a CI-needed change without the exception: %q", s)
		}
	}
}

func TestCIFixPromptNeverForbidsTheCIChangeWithoutException(t *testing.T) {
	got := ciFixPrompt(ciFixRequests)
	if strings.Contains(got, "never make it in a file another task of the goal owns, and") {
		t.Fatalf("prompt forbids a CI-needed change without exception:\n%s", got)
	}
}

func TestCIFixPromptUnchangedWithoutACIRequest(t *testing.T) {
	requests := []Finding{{Source: "operator", Issue: "also rename the flag"}}
	got := ciFixPrompt(requests)
	for _, s := range []string{"CI failure", "this wins over the rules about owned files", "may touch any file"} {
		if strings.Contains(got, s) {
			t.Errorf("prompt mentions a CI exception without a CI request: %q\n%s", s, got)
		}
	}
	if !strings.Contains(got, "Do not change these files, except one this task owns too. Documentation owned by another task is written by that task.\n\n") {
		t.Errorf("sibling sentence changed:\n%s", got)
	}
	if !strings.Contains(got, "Keep the changes made for these requests and never revert them.\n\n") {
		t.Errorf("request instruction changed:\n%s", got)
	}
	if !strings.Contains(got, "- A change outside the files the task owns is allowed only when the task's checks or check_cmd fail without it. Keep such a change minimal, "+ciFixOwnedRule+"and explain it in your summary") {
		t.Errorf("rules bullet changed:\n%s", got)
	}
}

func TestCIFixPromptRulesStayPlainWithoutRequests(t *testing.T) {
	got := ciFixPrompt(nil)
	if strings.Contains(got, "CI failure") || strings.Contains(got, "CI failure above") {
		t.Fatalf("prompt without requests mentions a CI failure:\n%s", got)
	}
	if !strings.Contains(got, "Keep such a change minimal, "+ciFixOwnedRule+"and explain it") {
		t.Errorf("rules bullet changed:\n%s", got)
	}
}
