package repotest

import (
	"strings"
	"testing"
)

func TestCheckWorkflowScopeAddsMacosForMacSpecificPathsOnly(t *testing.T) {
	wf := string(repoFile(t, ".github/workflows/check.yml"))
	scope := stepBlock(t, wf, "scope")
	for _, want := range []string{
		"internal/host/*",
		"internal/awake/*",
		"*_darwin.go",
		"internal/cli/run_awake*.go",
		`os='["ubuntu-latest", "macos-latest"]'`,
		`os='["ubuntu-latest"]'`,
		"push:refs/heads/review/*/ci-probe",
		`echo "os=$os" >> "$GITHUB_OUTPUT"`,
		"set -euo pipefail",
	} {
		if !strings.Contains(scope, want) {
			t.Errorf("scope step lacks %q", want)
		}
	}
	// Paths only: searching file text turned macOS on for a comment that mentions caffeinate.
	for _, gone := range []string{"git show", "grep", "caffeinate", "runtime.GOOS", "runtime\\.GOOS"} {
		if strings.Contains(scope, gone) {
			t.Errorf("scope step still searches file text (%q):\n%s", gone, scope)
		}
	}
}

func TestCheckWorkflowDecidesTheMatrixBeforeRequestingAMacosRunner(t *testing.T) {
	wf := string(repoFile(t, ".github/workflows/check.yml"))
	if !strings.Contains(wf, "os: ${{ fromJSON(needs.scope.outputs.os) }}") {
		t.Error("the check job's matrix does not come from the scope job")
	}
	if !strings.Contains(wf, "os: ${{ steps.scope.outputs.os }}") {
		t.Error("the scope job does not export os")
	}
	if b := stepBlock(t, wf, "make ci on macOS"); !strings.Contains(b, "if: needs.scope.outputs.docs_only != 'true' && matrix.os == 'macos-latest'\n") {
		t.Errorf("make ci on macOS is not run on every macOS leg the matrix holds:\n%s", b)
	}
	if strings.Contains(wf, "- name: macOS skipped") {
		t.Error("a macOS leg that only prints a skip is back: it waits for a macOS runner for nothing")
	}
	if strings.Contains(wf, "gate already runs make check on macOS") {
		t.Error("header still claims local gates run on macOS")
	}
}

func TestCheckWorkflowDoesNotCancelMasterRuns(t *testing.T) {
	wf := string(repoFile(t, ".github/workflows/check.yml"))
	if !strings.Contains(wf, "cancel-in-progress: ${{ github.ref != 'refs/heads/master' }}") {
		t.Error("check.yml cancels in-progress master runs: a burst of merges leaves master without a result")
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
