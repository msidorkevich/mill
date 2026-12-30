package repotest

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// gateScopeFakeGo logs "go <args>" and, for go list, runs the real go ($GATE_REAL_GO) in the
// isolated environment make passes on, so scripts/gate-pkgs.sh sees the packages of the temporary
// module. Every other go command (vet, test, the go run of actionlint) only logs and succeeds.
const gateScopeFakeGo = `#!/bin/sh
echo "go $*" >> "$FAKE_LOG"
if [ "$1" = list ]; then exec "$GATE_REAL_GO" "$@"; fi
exit 0
`

// gateScopeFakeTool logs "<name> <args>" and succeeds, printing nothing (gofmt -l lists no file).
const gateScopeFakeTool = `#!/bin/sh
echo "${0##*/} $*" >> "$FAKE_LOG"
exit 0
`

// gateScopeResult is what one make check run left behind.
type gateScopeResult struct {
	output string
	log    []string // one "<tool> <argv>" line per fake tool call, in order
	err    error
}

// gateScopeRun runs make check in a temporary module holding copies of the Makefile and the gate
// scripts, with fake go, gofmt and gotestsum next to the real date, sh and awk on PATH. changed is
// the content of the changed files list; the variable is unset when list is false.
func gateScopeRun(t *testing.T, list bool, changed string) gateScopeResult {
	t.Helper()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make is not installed")
	}
	realGo := gatePkgsRealGo(t)
	dir := gatePkgsTree(t)
	repoWriteFiles(t, dir, "Makefile", "scripts/gate-pkgs.sh", "scripts/gate-steps.sh",
		"scripts/contract-tests.txt", "scripts/lint-workflows.sh")
	gatePkgsWrite(t, filepath.Join(dir, ".github", "workflows", "check.yml"), "name: check\n")

	bin := t.TempDir()
	mkLinkDate(t, bin)
	for _, name := range []string{"sh", "awk", "echo", "mktemp", "rm", "grep", "head", "sort", "cat", "sed", "tr", "printf"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("%s is not installed", name)
		}
		if err := os.Symlink(path, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	testenv.WriteExecutable(t, filepath.Join(bin, "go"), []byte(gateScopeFakeGo))
	testenv.WriteExecutable(t, filepath.Join(bin, "gofmt"), []byte(gateScopeFakeTool))
	testenv.WriteExecutable(t, filepath.Join(bin, "gotestsum"), []byte(gateScopeFakeTool))

	logPath := filepath.Join(t.TempDir(), "argv.log")
	env := append([]string{"PATH=" + bin, "HOME=" + t.TempDir(), "FAKE_LOG=" + logPath,
		"GATE_REAL_GO=" + realGo, "MILL_TEST_REPORT_DIR="}, gatePkgsGoEnv(t)...)
	if list {
		env = append(env, "MILL_GATE_CHANGED_FILES="+gatePkgsList(t, changed))
	}
	cmd := exec.Command(makeBin, "check")
	cmd.Dir = dir
	cmd.Env = env
	out, runErr := cmd.CombinedOutput()

	var lines []string
	if data, err := os.ReadFile(logPath); err == nil {
		lines = strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return gateScopeResult{output: string(out), log: lines, err: runErr}
}

// gateScopeCalls returns the logged calls that start with prefix.
func gateScopeCalls(r gateScopeResult, prefix string) []string {
	var calls []string
	for _, l := range r.log {
		if l == prefix || strings.HasPrefix(l, prefix+" ") {
			calls = append(calls, l)
		}
	}
	return calls
}

// gateScopeHasCall reports whether a logged call starts with prefix, as whole words.
func gateScopeHasCall(r gateScopeResult, prefix string) bool {
	for _, l := range r.log {
		if l == prefix || strings.HasPrefix(l, prefix+" ") {
			return true
		}
	}
	return false
}

// gateScopeCheckBasics asserts that make exited 0, printed a duration line for each step in ran,
// a skipped line for each step in skipped, and no duration line for any step of mkDurSteps that is
// not in ran.
func gateScopeCheckBasics(t *testing.T, r gateScopeResult, ran, skipped []string) {
	t.Helper()
	if r.err != nil {
		t.Fatalf("make check failed: %v\n%s", r.err, r.output)
	}
	durLine := func(step string) bool {
		return regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(step) + `: \d+s$`).MatchString(r.output)
	}
	for _, step := range ran {
		if !durLine(step) {
			t.Errorf("make check printed no duration line for %s:\n%s", step, r.output)
		}
	}
	for _, step := range skipped {
		if !regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(step) + ` skipped: .+$`).MatchString(r.output) {
			t.Errorf("make check printed no skipped line for %s:\n%s", step, r.output)
		}
	}
	for _, step := range mkDurSteps {
		if !slices.Contains(ran, step) && durLine(step) {
			t.Errorf("make check printed a duration line for %s, which did not run:\n%s", step, r.output)
		}
	}
}

// gateScopeTestPkgs returns the package arguments the gotestsum calls ended with.
func gateScopeTestPkgs(r gateScopeResult) []string {
	var pkgs []string
	for _, c := range gateScopeCalls(r, "gotestsum") {
		i := strings.Index(c, " -- ")
		if i < 0 {
			continue
		}
		fields := strings.Fields(c[i+4:])
		pkgs = append(pkgs, fields[len(fields)-1])
	}
	return pkgs
}

func TestMakeGateGoOnlyChangeSkipsWorkflowLintAndVetsSelectedPackages(t *testing.T) {
	r := gateScopeRun(t, true, "internal/store/x.go\n")
	gateScopeCheckBasics(t, r, []string{"fmt", "vet", "vet-darwin", "test"}, []string{"lint-workflows"})
	if !strings.Contains(r.output, "lint-workflows skipped: ") {
		t.Errorf("no lint-workflows skipped line:\n%s", r.output)
	}
	if gateScopeHasCall(r, "go run") {
		t.Errorf("the workflow linter ran:\n%s", strings.Join(r.log, "\n"))
	}
	for _, want := range []string{
		"go vet -tags e2e ./internal/store",
		"go vet ./internal/store",
	} {
		if !gateScopeHasCall(r, want) {
			t.Errorf("no call %q:\n%s", want, strings.Join(r.log, "\n"))
		}
	}
	for _, c := range gateScopeCalls(r, "go vet") {
		if strings.Contains(c, "./...") {
			t.Errorf("go vet ran on ./...: %q", c)
		}
	}
	if got := len(gateScopeCalls(r, "go vet")); got != 3 {
		t.Errorf("%d go vet calls, want 3 (one plain, two with -tags e2e):\n%s", got, strings.Join(r.log, "\n"))
	}
	if !gateScopeHasCall(r, "gofmt -l .") {
		t.Errorf("gofmt did not run:\n%s", strings.Join(r.log, "\n"))
	}
	if got := gateScopeTestPkgs(r); len(got) != 1 || got[0] != "./internal/store" {
		t.Errorf("tests ran %v, want [./internal/store]", got)
	}
}

func TestMakeGateWorkflowChangeRunsWorkflowLint(t *testing.T) {
	r := gateScopeRun(t, true, ".github/workflows/check.yml\n")
	gateScopeCheckBasics(t, r, mkDurSteps, nil)
	if !gateScopeHasCall(r, "go run") {
		t.Errorf("the workflow linter did not run:\n%s", strings.Join(r.log, "\n"))
	}
	if strings.Contains(r.output, "lint-workflows skipped") {
		t.Errorf("lint-workflows was reported skipped:\n%s", r.output)
	}
}

func TestMakeGateDocsOnlyChangeSkipsFmtAndVet(t *testing.T) {
	r := gateScopeRun(t, true, "docs/GUIDE.md\n")
	gateScopeCheckBasics(t, r, []string{"test"}, []string{"fmt", "vet", "vet-darwin", "lint-workflows"})
	if gateScopeHasCall(r, "gofmt") {
		t.Errorf("gofmt ran:\n%s", strings.Join(r.log, "\n"))
	}
	if gateScopeHasCall(r, "go vet") {
		t.Errorf("go vet ran:\n%s", strings.Join(r.log, "\n"))
	}
	if got := gateScopeTestPkgs(r); len(got) != 1 || got[0] != "./internal/repotest" {
		t.Errorf("tests ran %v, want [./internal/repotest]", got)
	}
}

func TestMakeGateWithoutAListRunsEverything(t *testing.T) {
	r := gateScopeRun(t, false, "")
	gateScopeCheckBasics(t, r, mkDurSteps, nil)
	if !gateScopeHasCall(r, "gofmt -l .") {
		t.Errorf("gofmt did not run:\n%s", strings.Join(r.log, "\n"))
	}
	if !gateScopeHasCall(r, "go run") {
		t.Errorf("the workflow linter did not run:\n%s", strings.Join(r.log, "\n"))
	}
	vets := gateScopeCalls(r, "go vet")
	// vet, then the darwin vet without and with the e2e tag.
	if len(vets) != 3 {
		t.Fatalf("%d go vet calls, want 3:\n%s", len(vets), strings.Join(r.log, "\n"))
	}
	for _, c := range vets {
		if !strings.HasSuffix(c, " ./...") {
			t.Errorf("go vet did not run on ./...: %q", c)
		}
	}
	if got := gateScopeTestPkgs(r); len(got) != 1 || got[0] != "./..." {
		t.Errorf("tests ran %v, want [./...]", got)
	}
	if gateScopeHasCall(r, "go test") {
		t.Errorf("contract tests ran although every package did:\n%s", strings.Join(r.log, "\n"))
	}
}
