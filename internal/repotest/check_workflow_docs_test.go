package repotest

import (
	"regexp"
	"strings"
	"testing"
)

// stepBlock returns the text of the workflow step named name, up to the next step.
func stepBlock(t *testing.T, wf, name string) string {
	t.Helper()
	start := strings.Index(wf, "- name: "+name+"\n")
	if start < 0 {
		t.Fatalf("check.yml has no step %q", name)
	}
	rest := wf[start+len("- name: "):]
	if end := regexp.MustCompile(`\n      (- |#)`).FindStringIndex(rest); end != nil {
		rest = rest[:end[0]]
	}
	return rest
}

func TestCheckWorkflowRunsOnlyDocTestsForDocsOnlyPullRequests(t *testing.T) {
	wf := string(repoFile(t, ".github/workflows/check.yml"))

	jobs := wf[strings.Index(wf, "\njobs:\n"):]
	if n := len(regexp.MustCompile(`(?m)^  [A-Za-z0-9_-]+:\s*$`).FindAllString(jobs, -1)); n != 1 {
		t.Errorf("check.yml has %d jobs, want 1", n)
	}
	if !regexp.MustCompile(`(?m)^  check:\s*$`).MatchString(jobs) {
		t.Error("check.yml has no job check")
	}
	if regexp.MustCompile(`(?m)^    if:`).MatchString(jobs) {
		t.Error("job check has a job-level if")
	}

	for _, want := range []string{"push:", "pull_request:", "schedule:", "workflow_dispatch:"} {
		if !strings.Contains(wf, "\n  "+want) {
			t.Errorf("check.yml lacks the trigger %q", want)
		}
	}
	if !strings.Contains(wf, "fetch-depth: 0") {
		t.Error("checkout lacks fetch-depth: 0")
	}

	scope := stepBlock(t, wf, "scope")
	for _, want := range []string{
		"id: scope",
		"if: github.event_name == 'pull_request'",
		"github.event.pull_request.base.sha",
		"git diff --name-only",
		"docs/*.md",
		"set -euo pipefail",
		"docs_only=",
	} {
		if !strings.Contains(scope, want) {
			t.Errorf("scope step lacks %q", want)
		}
	}

	if mk := stepBlock(t, wf, "make ci"); !strings.Contains(mk, "if: steps.scope.outputs.docs_only != 'true'") {
		t.Errorf("make ci step is not guarded by docs_only != 'true':\n%s", mk)
	}

	doc := stepBlock(t, wf, "doc tests")
	for _, want := range []string{"if: steps.scope.outputs.docs_only == 'true'", "./internal/repotest", "--junitfile ${{ runner.temp }}/junit.xml"} {
		if !strings.Contains(doc, want) {
			t.Errorf("doc tests step lacks %q", want)
		}
	}
}
