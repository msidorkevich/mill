package gate

import (
	"context"
	"strings"
	"testing"
)

// TestBuildFailTriageNamesThePackageAndCompilerMessage uses testdata/reports/go-test-build-fail.json.
// It is the unedited output of `go test -json ./...` (go 1.24) run in a temporary module
// example.com/bf whose bf.go has `func F() int { return x }` and whose bf_test.go calls F:
// two build-output events and a build-fail event (ImportPath "example.com/bf
// [example.com/bf.test]"), then the package's start, output and fail events with FailedBuild.
func TestBuildFailTriageNamesThePackageAndCompilerMessage(t *testing.T) {
	t.Parallel()
	fx := reportDirFixture(t, "go-test-build-fail.json")
	o := reportDirOpts(t, "cp "+reportDirShellQuote(fx)+` "$MILL_TEST_REPORT_DIR/go-test-build-fail.json"; exit 1`)
	r := Run(context.Background(), o)
	if r.Passed || len(r.Commands) != 1 || r.Commands[0].Exit != 1 {
		t.Fatalf("result = %+v", r)
	}
	rep := r.Commands[0].Tests
	if rep == nil {
		t.Fatal("Tests is nil, want the build failure from the report")
	}
	keys := rep.FailedKeys()
	if len(keys) != 1 || keys[0] != goPkgKey+"example.com/bf" {
		t.Fatalf("failed keys = %q, want [%q]", keys, goPkgKey+"example.com/bf")
	}
	out, ok := rep.Output(keys[0])
	if !ok || !strings.Contains(out, "undefined: x") {
		t.Fatalf("output of %q = %q, want the compiler message %q", keys[0], out, "undefined: x")
	}
	if !strings.Contains(out, "bf.go:3:23") {
		t.Errorf("output = %q, want the file position of the error", out)
	}
	failed, ok, err := FailedTests(r.Commands[0])
	if err != nil || !ok || len(failed) != 1 || failed[0] != keys[0] {
		t.Errorf("FailedTests = %v, %v, %v; want [%q]", failed, ok, err, keys[0])
	}
}
