package repotest

import (
	"strings"
	"testing"
)

func TestCheckWorkflowScopeSetsMacosForMacSpecificPaths(t *testing.T) {
	wf := string(repoFile(t, ".github/workflows/check.yml"))
	scope := stepBlock(t, wf, "scope")
	for _, want := range []string{
		"internal/host/",
		"internal/awake/",
		"_darwin.go",
		"internal/cli/run_awake",
		"caffeinate",
		"runtime\\.GOOS",
		"//go:build",
		"darwin",
		"macos=",
		"set -euo pipefail",
	} {
		if !strings.Contains(scope, want) {
			t.Errorf("scope step lacks %q", want)
		}
	}
}

func TestCheckWorkflowRunsMacosOnPullRequestsOnlyWhenScoped(t *testing.T) {
	wf := string(repoFile(t, ".github/workflows/check.yml"))
	matrix := wf[strings.Index(wf, "os: ${{"):]
	matrix = matrix[:strings.Index(matrix, "\n")]
	if !strings.Contains(matrix, "macos-latest") || strings.Contains(matrix, "github.event_name == 'pull_request'") {
		t.Errorf("matrix must include macos-latest for pull requests: %s", matrix)
	}
	if !strings.Contains(matrix, "/ci-probe") {
		t.Errorf("matrix must keep ci-probe pushes Linux only: %s", matrix)
	}
	for _, name := range []string{"make ci", "doc tests"} {
		if b := stepBlock(t, wf, name); !strings.Contains(b, "steps.scope.outputs.macos == 'true'") {
			t.Errorf("step %q is not conditioned on the macos output:\n%s", name, b)
		}
	}
	if b := stepBlock(t, wf, "macOS skipped"); !strings.Contains(b, "macOS skipped") {
		t.Errorf("skip step lacks its message:\n%s", b)
	}
	if strings.Contains(wf, "gate already runs make check on macOS") {
		t.Error("header still claims local gates run on macOS")
	}
}
