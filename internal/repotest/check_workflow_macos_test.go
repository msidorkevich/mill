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
	for _, name := range []string{"make ci on macOS", "doc tests"} {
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

func TestCheckWorkflowRunsMacosWithMoreParallelTestsAndInternalCliSplit(t *testing.T) {
	wf := string(repoFile(t, ".github/workflows/check.yml"))

	linux := stepBlock(t, wf, "make ci")
	for _, want := range []string{
		"matrix.os != 'macos-latest'",
		`run: make ci GOTESTFLAGS="-count=1 -timeout=20m" JUNITFILE=${{ runner.temp }}/junit.xml`,
	} {
		if !strings.Contains(linux, want) {
			t.Errorf("Linux make ci step lacks %q:\n%s", want, linux)
		}
	}
	if strings.Contains(linux, "-parallel") || strings.Contains(linux, "CI_PKGS") {
		t.Errorf("Linux make ci step changed its flags:\n%s", linux)
	}

	mac := stepBlock(t, wf, "make ci on macOS")
	for _, want := range []string{
		"matrix.os == 'macos-latest'",
		"set -euo pipefail",
		`flags="-count=1 -timeout=20m -parallel=8"`,
		`cli=$(go list ./internal/cli)`,
		`others=$(go list -tags e2e ./... | grep -vxF "$cli" | tr '\n' ' ')`,
		`make ci GOTESTFLAGS="$flags" CI_PKGS="$others" JUNITFILE="$JUNITDIR/junit.xml" || status=1`,
		`make ci GOTESTFLAGS="$flags -run '^Test[A-P]'" CI_PKGS=./internal/cli JUNITFILE="$JUNITDIR/junit-cli-1.xml" || status=1`,
		`make ci GOTESTFLAGS="$flags -skip '^Test[A-P]'" CI_PKGS=./internal/cli JUNITFILE="$JUNITDIR/junit-cli-2.xml" || status=1`,
		`exit "$status"`,
	} {
		if !strings.Contains(mac, want) {
			t.Errorf("macOS make ci step lacks %q:\n%s", want, mac)
		}
	}
	if n := strings.Count(mac, "make ci GOTESTFLAGS="); n != 3 {
		t.Errorf("macOS make ci step runs make ci %d times, want 3 (other packages, two internal/cli shards):\n%s", n, mac)
	}

	if !strings.Contains(wf, "path: ${{ runner.temp }}/junit*.xml") {
		t.Error("upload step does not upload every JUnit report of the macOS shards")
	}
	for _, stale := range []string{"8-10 minutes", "takes 8-10"} {
		if strings.Contains(wf, stale) {
			t.Errorf("check.yml still claims %q", stale)
		}
	}
	for _, want := range []string{"2450s", "687s", "3 CPUs", "-parallel=8"} {
		if !strings.Contains(wf, want) {
			t.Errorf("check.yml header lacks the measured macOS figure %q", want)
		}
	}
}
