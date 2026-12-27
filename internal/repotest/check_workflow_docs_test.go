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
	names := regexp.MustCompile(`(?m)^  ([A-Za-z0-9_-]+):\s*$`).FindAllStringSubmatch(jobs, -1)
	if len(names) != 2 || names[0][1] != "scope" || names[1][1] != "check" {
		t.Errorf("check.yml jobs = %v, want scope then check", names)
	}
	if !regexp.MustCompile(`(?m)^    needs: scope\s*$`).MatchString(jobs) {
		t.Error("job check does not need scope")
	}
	if regexp.MustCompile(`(?m)^    if:`).MatchString(jobs) {
		t.Error("a job has a job-level if")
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
		"EVENT: ${{ github.event_name }}",
		`[ "$EVENT" = pull_request ]`,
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

	if mk := stepBlock(t, wf, "make ci"); !strings.Contains(mk, "if: needs.scope.outputs.docs_only != 'true'") {
		t.Errorf("make ci step is not guarded by docs_only != 'true':\n%s", mk)
	}

	doc := stepBlock(t, wf, "doc tests")
	for _, want := range []string{"if: needs.scope.outputs.docs_only == 'true'", "./internal/repotest", "--junitfile ${{ runner.temp }}/junit.xml"} {
		if !strings.Contains(doc, want) {
			t.Errorf("doc tests step lacks %q", want)
		}
	}
}
