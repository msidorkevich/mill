package repotest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// mkFakeTool records its name, argv and git maintenance setting, prints one line of
// output and exits with $FAKE_EXIT. It uses shell builtins only: PATH holds nothing else.
const mkFakeTool = `#!/bin/sh
{
	printf '%s\n' "${0##*/}"
	for a in "$@"; do printf '%s\n' "$a"; done
} >> "$FAKE_LOG"
printf '%s' "$GIT_CONFIG_COUNT" > "$FAKE_LOG.gitconfig"
echo '{"Action":"fake"}'
exit "$FAKE_EXIT"
`

// mkTargets maps each make target to the go test arguments it must pass.
var mkTargets = map[string][]string{
	"test":  {"-tags", "e2e", "-count=1", "./..."},
	"flaky": {"-tags", "e2e", "-count=3", "-race", "-timeout", "30m", "./..."},
}

type mkRun struct {
	target    string
	gotestsum bool   // whether gotestsum is on PATH
	reportDir bool   // whether MILL_TEST_REPORT_DIR is set
	junitFile string // JUNITFILE make variable, when non-empty
	defaults  bool   // leave GOTESTFLAGS to the Makefile's default
	exit      string // exit status of the fake tools
}

type mkResult struct {
	argv      []string // tool name followed by its arguments
	output    string
	reportDir string
	err       error
}

// mkRunMake runs a target of a copy of the Makefile with only the fake tools on PATH.
func mkRunMake(t *testing.T, r mkRun) mkResult {
	t.Helper()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make is not installed")
	}
	makefile := repoFile(t, "Makefile")
	// The space in the report directory checks that the recipe quotes it.
	dir, bin, reports := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "test reports")
	if err := os.Mkdir(reports, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Makefile"), makefile, 0o644); err != nil {
		t.Fatal(err)
	}
	mkLinkDate(t, bin)
	tools := []string{"go"}
	if r.gotestsum {
		tools = append(tools, "gotestsum")
	}
	for _, name := range tools {
		testenv.WriteExecutable(t, filepath.Join(bin, name), []byte(mkFakeTool))
	}

	args := []string{r.target}
	if r.junitFile != "" {
		args = append(args, "JUNITFILE="+r.junitFile)
	}
	if r.target == "test" && !r.defaults {
		args = append(args, "GOTESTFLAGS=-count=1")
	}
	log := filepath.Join(dir, "argv.log")
	cmd := exec.Command(makeBin, args...)
	cmd.Dir = dir
	// A fresh environment: nothing from an outer make (MAKEFLAGS) or the caller leaks in.
	cmd.Env = []string{"PATH=" + bin, "HOME=" + dir, "FAKE_LOG=" + log, "FAKE_EXIT=" + r.exit}
	if r.reportDir {
		cmd.Env = append(cmd.Env, "MILL_TEST_REPORT_DIR="+reports)
	} else {
		cmd.Env = append(cmd.Env, "MILL_TEST_REPORT_DIR=")
	}
	out, runErr := cmd.CombinedOutput()

	recorded, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("no tool ran: %v\n%s", err, out)
	}
	gitConfig, err := os.ReadFile(log + ".gitconfig")
	if err != nil {
		t.Fatal(err)
	}
	if string(gitConfig) != "3" {
		t.Errorf("GIT_CONFIG_COUNT = %q, want 3", gitConfig)
	}
	return mkResult{
		argv:      strings.Split(strings.TrimSuffix(string(recorded), "\n"), "\n"),
		output:    string(out),
		reportDir: reports,
		err:       runErr,
	}
}

func TestMakeRunsGotestsumWithRequestedReports(t *testing.T) {
	for target, testArgs := range mkTargets {
		for _, reportDir := range []bool{false, true} {
			for _, junit := range []string{"", "junit report.xml"} {
				res := mkRunMake(t, mkRun{target: target, gotestsum: true, reportDir: reportDir, junitFile: junit, exit: "0"})
				if res.err != nil {
					t.Fatalf("make %s: %v\n%s", target, res.err, res.output)
				}
				// make runs without a terminal here, as in a gate log or CI: one line per package.
				want := []string{"gotestsum", "--format", "pkgname-and-test-fails"}
				if reportDir {
					want = append(want, "--jsonfile", filepath.Join(res.reportDir, "go-test.json"))
				}
				if junit != "" {
					want = append(want, "--junitfile", junit)
				}
				want = append(append(want, "--"), testArgs...)
				if !slices.Equal(res.argv, want) {
					t.Errorf("make %s (reportDir=%v junit=%q) ran %q, want %q", target, reportDir, junit, res.argv, want)
				}
			}
		}
	}
}

func TestMakeFallsBackToGoTestWithoutGotestsum(t *testing.T) {
	for target, testArgs := range mkTargets {
		res := mkRunMake(t, mkRun{target: target, exit: "0"})
		if res.err != nil {
			t.Fatalf("make %s: %v\n%s", target, res.err, res.output)
		}
		if want := append([]string{"go", "test"}, testArgs...); !slices.Equal(res.argv, want) {
			t.Errorf("make %s ran %q, want %q", target, res.argv, want)
		}
		if !strings.Contains(res.output, `{"Action":"fake"}`) {
			t.Errorf("make %s did not show the test output:\n%s", target, res.output)
		}
	}
}

func TestMakeFallbackWritesJSONReport(t *testing.T) {
	for target, testArgs := range mkTargets {
		res := mkRunMake(t, mkRun{target: target, reportDir: true, exit: "0"})
		if res.err != nil {
			t.Fatalf("make %s: %v\n%s", target, res.err, res.output)
		}
		if want := append([]string{"go", "test", "-json"}, testArgs...); !slices.Equal(res.argv, want) {
			t.Errorf("make %s ran %q, want %q", target, res.argv, want)
		}
		path := filepath.Join(res.reportDir, "go-test.json")
		report, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(report) != "{\"Action\":\"fake\"}\n" {
			t.Errorf("make %s report = %q", target, report)
		}
		if !strings.Contains(res.output, "results to "+path) {
			t.Errorf("make %s did not say where the results went:\n%s", target, res.output)
		}
	}
}

func TestMakeFailsWithTheTestRunStatus(t *testing.T) {
	for target := range mkTargets {
		for _, gotestsum := range []bool{false, true} {
			for _, reportDir := range []bool{false, true} {
				res := mkRunMake(t, mkRun{target: target, gotestsum: gotestsum, reportDir: reportDir, exit: "7"})
				var exitErr *exec.ExitError
				if !errors.As(res.err, &exitErr) {
					t.Fatalf("make %s (gotestsum=%v reportDir=%v): err = %v, want a failure\n%s",
						target, gotestsum, reportDir, res.err, res.output)
				}
				// make itself exits 2; it reports the recipe's status as "Error 7".
				if !strings.Contains(res.output, "Error 7") {
					t.Errorf("make %s (gotestsum=%v reportDir=%v) lost status 7:\n%s", target, gotestsum, reportDir, res.output)
				}
			}
		}
	}
}

func TestMakeTestTimeoutDefaultsTo20mAndIsReplacedByGOTESTFLAGS(t *testing.T) {
	for _, gotestsum := range []bool{false, true} {
		for defaults, flag := range map[bool]string{true: "-timeout=20m", false: "-count=1"} {
			res := mkRunMake(t, mkRun{target: "test", gotestsum: gotestsum, defaults: defaults, exit: "0"})
			if res.err != nil {
				t.Fatalf("make test: %v\n%s", res.err, res.output)
			}
			want := []string{"go", "test", "-tags", "e2e", flag, "./..."}
			if gotestsum {
				want = []string{"gotestsum", "--format", "pkgname-and-test-fails", "--", "-tags", "e2e", flag, "./..."}
			}
			if !slices.Equal(res.argv, want) {
				t.Errorf("make test (gotestsum=%v defaults=%v) ran %q, want %q", gotestsum, defaults, res.argv, want)
			}
		}
	}
}

// TestMakeGitConfigEnvironmentIsIndependentOfTheCheckoutPath runs the check target from two
// directories and wants the same GIT_CONFIG_* environment, with no checkout path in it.
func TestMakeGitConfigEnvironmentIsIndependentOfTheCheckoutPath(t *testing.T) {
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make is not installed")
	}
	makefile := repoFile(t, "Makefile")
	// The fake tool prints every exported variable; sh -c "export -p" is not on PATH.
	const dumper = "#!/bin/sh\nexport -p > \"$FAKE_LOG\"\nexit 0\n"
	envOf := func() (string, string) {
		dir, bin := t.TempDir(), t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "Makefile"), makefile, 0o644); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"go", "gofmt", "gotestsum"} {
			testenv.WriteExecutable(t, filepath.Join(bin, name), []byte(dumper))
		}
		log := filepath.Join(dir, "env.log")
		cmd := exec.Command(makeBin, "test", "GOTESTFLAGS=-count=1")
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + bin, "HOME=" + dir, "FAKE_LOG=" + log, "MILL_TEST_REPORT_DIR="}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("make test: %v\n%s", err, out)
		}
		data, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		var gitConfig []string
		for _, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line, "GIT_CONFIG_") {
				// export -p quotes values with ' in dash (Linux /bin/sh) and with " in
				// macOS sh; compare them in one form.
				gitConfig = append(gitConfig, strings.ReplaceAll(line, "'", "\""))
			}
			if strings.Contains(line, dir) && !strings.HasPrefix(line, "export FAKE_LOG=") &&
				!strings.HasPrefix(line, "export HOME=") && !strings.HasPrefix(line, "export PWD=") &&
				!strings.HasPrefix(line, "export OLDPWD=") {
				t.Errorf("exported variable contains the checkout path: %s", line)
			}
		}
		slices.Sort(gitConfig)
		return strings.Join(gitConfig, "\n"), dir
	}
	first, _ := envOf()
	second, _ := envOf()
	if first == "" {
		t.Fatal("no GIT_CONFIG_* variable was exported")
	}
	if first != second {
		t.Errorf("GIT_CONFIG_* differs between directories:\n%s\n---\n%s", first, second)
	}
	for _, want := range []string{"GIT_CONFIG_GLOBAL=\"/dev/null\"", "GIT_CONFIG_NOSYSTEM=\"1\"",
		"GIT_CONFIG_KEY_2=\"user.useConfigOnly\"", "GIT_CONFIG_VALUE_2=\"true\"",
		"GIT_CONFIG_KEY_0=\"maintenance.auto\"", "GIT_CONFIG_KEY_1=\"gc.auto\""} {
		if !strings.Contains(first, want) {
			t.Errorf("GIT_CONFIG_* lacks %s:\n%s", want, first)
		}
	}
}

// mkFakeCacheCheck records its exported variables and exits with $FAKE_EXIT. It stands in for
// scripts/cachecheck.sh.
const mkFakeCacheCheck = `#!/bin/sh
export -p > "$FAKE_LOG.cachecheck"
exit "$FAKE_EXIT"
`

// mkFakeGo records its exported variables and exits 0, so make check and make test can run.
const mkFakeGo = `#!/bin/sh
export -p > "$FAKE_LOG.go-env"
exit 0
`

// mkCacheCheckRun is the outcome of one make run in a copy of the Makefile with a fake
// scripts/cachecheck.sh.
type mkCacheCheckRun struct {
	ran    bool   // whether the fake scripts/cachecheck.sh ran
	script string // the variables it exported, with single quotes turned into double quotes
	goEnv  string // the variables the fake go tool exported, normalized the same way
	output string
	err    error
}

// mkRunCacheCheck runs make with args in a copy of the Makefile, next to a fake
// scripts/cachecheck.sh that exits with exit. Only the fake go, gofmt and gotestsum tools are on
// PATH. extraEnv is added to the environment of make.
func mkRunCacheCheck(t *testing.T, exit string, extraEnv []string, args ...string) mkCacheCheckRun {
	t.Helper()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make is not installed")
	}
	makefile := repoFile(t, "Makefile")
	dir, bin := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Makefile"), makefile, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	testenv.WriteExecutable(t, filepath.Join(dir, "scripts", "cachecheck.sh"), []byte(mkFakeCacheCheck))
	// make check lints the workflows: the real script runs, with the fake go as actionlint.
	repoWriteFiles(t, dir, "scripts/lint-workflows.sh")
	if err := os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".github", "workflows", "w.yml"), []byte("on: push\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mkLinkDate(t, bin)
	testenv.WriteExecutable(t, filepath.Join(bin, "go"), []byte(mkFakeGo))
	testenv.WriteExecutable(t, filepath.Join(bin, "gofmt"), []byte("#!/bin/sh\nexit 0\n"))

	log := filepath.Join(dir, "argv.log")
	cmd := exec.Command(makeBin, args...)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + bin, "HOME=" + dir, "FAKE_LOG=" + log, "FAKE_EXIT=" + exit,
		"MILL_TEST_REPORT_DIR="}, extraEnv...)
	out, runErr := cmd.CombinedOutput()
	res := mkCacheCheckRun{output: string(out), err: runErr}
	script, err := os.ReadFile(log + ".cachecheck")
	switch {
	case err == nil:
		res.ran = true
		res.script = mkNormalizeExports(string(script))
	case !errors.Is(err, os.ErrNotExist):
		t.Fatal(err)
	}
	goEnv, err := os.ReadFile(log + ".go-env")
	switch {
	case err == nil:
		res.goEnv = mkNormalizeExports(string(goEnv))
	case !errors.Is(err, os.ErrNotExist):
		t.Fatal(err)
	}
	return res
}

// mkNormalizeExports quotes an `export -p` listing the same way in every shell: dash prints single
// quotes and macOS sh double quotes.
func mkNormalizeExports(listing string) string {
	return strings.ReplaceAll(listing, "'", "\"")
}

// mkGitConfigLines returns the GIT_CONFIG_* lines of a normalized listing, sorted.
func mkGitConfigLines(listing string) []string {
	var lines []string
	for _, line := range strings.Split(listing, "\n") {
		if strings.Contains(line, "GIT_CONFIG_") {
			lines = append(lines, line)
		}
	}
	slices.Sort(lines)
	return lines
}

func TestMakeCacheCheckRunsTheScript(t *testing.T) {
	res := mkRunCacheCheck(t, "0", nil, "cache-check")
	if res.err != nil {
		t.Fatalf("make cache-check: %v\n%s", res.err, res.output)
	}
	if !res.ran {
		t.Fatalf("make cache-check did not run scripts/cachecheck.sh:\n%s", res.output)
	}
}

func TestMakeCacheCheckFailsWhenTheScriptFails(t *testing.T) {
	res := mkRunCacheCheck(t, "3", nil, "cache-check")
	var exitErr *exec.ExitError
	if !errors.As(res.err, &exitErr) {
		t.Fatalf("make cache-check: err = %v, want a failure\n%s", res.err, res.output)
	}
	if !strings.Contains(res.output, "Error 3") {
		t.Errorf("make cache-check lost the script's status 3:\n%s", res.output)
	}
}

func TestMakeCacheCheckPassesTOUCHAsVariableAndEnvironment(t *testing.T) {
	tests := []struct {
		name     string
		extraEnv []string
		args     []string
		want     bool // whether the script sees TOUCH=1 in its environment
	}{
		{"make variable", nil, []string{"cache-check", "TOUCH=1"}, true},
		{"environment", []string{"TOUCH=1"}, []string{"cache-check"}, true},
		{"unset", nil, []string{"cache-check"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := mkRunCacheCheck(t, "0", tt.extraEnv, tt.args...)
			if res.err != nil {
				t.Fatalf("make %v: %v\n%s", tt.args, res.err, res.output)
			}
			if !res.ran {
				t.Fatalf("make %v did not run the script:\n%s", tt.args, res.output)
			}
			if got := strings.Contains(res.script, "export TOUCH=\"1\"\n"); got != tt.want {
				t.Errorf("script sees TOUCH=1 = %v, want %v; exports:\n%s", got, tt.want, res.script)
			}
		})
	}
}

func TestMakeCacheCheckGetsTheGitConfigOfTheTests(t *testing.T) {
	cacheCheck := mkRunCacheCheck(t, "0", nil, "cache-check")
	if cacheCheck.err != nil {
		t.Fatalf("make cache-check: %v\n%s", cacheCheck.err, cacheCheck.output)
	}
	test := mkRunCacheCheck(t, "0", nil, "test")
	if test.err != nil {
		t.Fatalf("make test: %v\n%s", test.err, test.output)
	}
	want := mkGitConfigLines(test.goEnv)
	if len(want) == 0 {
		t.Fatalf("make test exported no GIT_CONFIG_* variable:\n%s", test.goEnv)
	}
	if got := mkGitConfigLines(cacheCheck.script); !slices.Equal(got, want) {
		t.Errorf("cache-check GIT_CONFIG_* = %q, want the same as make test: %q", got, want)
	}
}

func TestMakeCheckDoesNotRunCacheCheck(t *testing.T) {
	res := mkRunCacheCheck(t, "0", nil, "check")
	if res.err != nil {
		t.Fatalf("make check: %v\n%s", res.err, res.output)
	}
	if res.ran {
		t.Errorf("make check ran scripts/cachecheck.sh:\n%s", res.output)
	}
}

// mkDryRun returns what `make -n target` prints, with the fake-free Makefile of the repository.
func mkDryRun(t *testing.T, target string, args ...string) string {
	t.Helper()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make is not installed")
	}
	cmd := exec.Command(makeBin, append([]string{"-n", target}, args...)...)
	// A copy of the repository's Makefile and scripts: make reads nothing of the checkout.
	cmd.Dir = t.TempDir()
	repoWriteFiles(t, cmd.Dir, "Makefile", "scripts/gate-pkgs.sh", "scripts/gate-steps.sh", "scripts/contract-tests.txt", "scripts/stress.sh", "scripts/cachecheck.sh", "scripts/cachecheck-allowed.txt", "scripts/lint-workflows.sh")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "MILL_TEST_REPORT_DIR="}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("make -n %s: %v\n%s", target, err, out)
	}
	return string(out)
}

func TestMakeVetCompilesE2ETaggedTests(t *testing.T) {
	if out := mkDryRun(t, "vet"); !strings.Contains(out, "go vet -tags e2e ./...") {
		t.Errorf("make vet does not run go vet -tags e2e ./...:\n%s", out)
	}
}

// The gate (make check) runs the same tests as CI (make ci) for the packages it tests, the
// end-to-end tests included, so a broken end-to-end test fails the gate before the PR is published.
func TestMakeTestAndCheckRunTheE2ETests(t *testing.T) {
	for _, target := range []string{"test", "check"} {
		out := mkDryRun(t, target, "GOTESTFLAGS=-count=1")
		if !strings.Contains(out, "-- -tags e2e -count=1 ./...") || !strings.Contains(out, "go test -tags e2e -count=1 ./...") {
			t.Errorf("make %s does not run the tests with -tags e2e and GOTESTFLAGS:\n%s", target, out)
		}
	}
}

func TestMakeCIChecksFormatVetsAndRunsEveryTestWithTheE2ETag(t *testing.T) {
	out := mkDryRun(t, "ci", "GOTESTFLAGS=-count=1 -timeout=20m", "JUNITFILE=junit.xml")
	order := []string{"gofmt -l .", "go vet -tags e2e ./...", "-- -tags e2e -count=1 -timeout=20m ./...", "go test -tags e2e -count=1 -timeout=20m ./..."}
	last := -1
	for _, want := range order {
		i := strings.Index(out, want)
		if i < 0 {
			t.Fatalf("make ci does not run %q:\n%s", want, out)
		}
		if want != "go test -tags e2e -count=1 -timeout=20m ./..." {
			if i < last {
				t.Errorf("make ci runs %q out of order:\n%s", want, out)
			}
			last = i
		}
	}
	if !strings.Contains(out, `--junitfile "junit.xml"`) {
		t.Errorf("make ci does not pass JUNITFILE to gotestsum:\n%s", out)
	}
}

func TestMakeCITestsOnlyTheCIPkgsGiven(t *testing.T) {
	out := mkDryRun(t, "ci", "GOTESTFLAGS=-count=1 -timeout=20m -parallel=8 -run '^Test[A-P]'", "CI_PKGS=./internal/cli")
	for _, want := range []string{"-- -tags e2e -count=1 -timeout=20m -parallel=8 -run '^Test[A-P]' ./internal/cli", "go test -tags e2e -count=1 -timeout=20m -parallel=8 -run '^Test[A-P]' ./internal/cli"} {
		if !strings.Contains(out, want) {
			t.Errorf("make ci CI_PKGS=./internal/cli does not run %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "-tags e2e -count=1 -timeout=20m -parallel=8 -run '^Test[A-P]' ./...") {
		t.Errorf("make ci CI_PKGS=./internal/cli still tests ./...:\n%s", out)
	}
}

func TestMakeFlakyRunsEveryTestWithTheE2ETag(t *testing.T) {
	if out := mkDryRun(t, "flaky"); !strings.Contains(out, "-tags e2e -count=3 -race") {
		t.Errorf("make flaky lacks -tags e2e:\n%s", out)
	}
}

func TestCheckWorkflowRunsMakeCIUncachedAndUploadsTheReport(t *testing.T) {
	wf := string(repoFile(t, ".github/workflows/check.yml"))
	for _, want := range []string{`run: make ci GOTESTFLAGS="-count=1 -timeout=20m" JUNITFILE=`, "actions/upload-artifact@v4"} {
		if !strings.Contains(wf, want) {
			t.Errorf("check.yml lacks %q", want)
		}
	}
	if strings.Contains(wf, "run: make check") {
		t.Error("check.yml still runs make check")
	}
}

func TestMakeCheckAndCIRunLintWorkflowsBeforeTheTests(t *testing.T) {
	for _, target := range []string{"check", "ci"} {
		out := mkDryRun(t, target, "GOTESTFLAGS=-count=1")
		lint := strings.Index(out, "ACTIONLINT_VERSION=v1.7.12 /bin/sh scripts/lint-workflows.sh .github/workflows")
		vet := strings.Index(out, "go vet -tags e2e ./...")
		test := strings.Index(out, "go test ")
		if lint < 0 || vet < 0 || test < 0 || !(vet < lint && lint < test) {
			t.Errorf("make %s does not run vet, lint-workflows and the tests in that order:\n%s", target, out)
		}
	}
}

// mkGateStepTool records its name and arguments, one line per call, and exits 0. As go, it answers
// the go list -m of scripts/gate-pkgs.sh with a module in the current directory.
const mkGateStepTool = `#!/bin/sh
printf '%s %s\n' "${0##*/}" "$*" >> "$FAKE_LOG"
if [ "${0##*/} $1 $2" = "go list -m" ]; then echo "example.com/m $PWD"; fi
exit 0
`

// mkGateStepsRun runs make check in a copy of the Makefile and its gate scripts, with fake go and
// gofmt tools and a fake scripts/lint-workflows.sh that record their calls. changed is the content
// of the MILL_GATE_CHANGED_FILES list. A non-empty gateSteps replaces scripts/gate-steps.sh. It
// returns what make printed and the recorded calls.
func mkGateStepsRun(t *testing.T, changed, gateSteps string) (output, calls string) {
	t.Helper()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make is not installed")
	}
	dir, bin := t.TempDir(), t.TempDir()
	repoWriteFiles(t, dir, "Makefile", "scripts/gate-pkgs.sh", "scripts/gate-steps.sh", "scripts/contract-tests.txt")
	if gateSteps != "" {
		testenv.WriteExecutable(t, filepath.Join(dir, "scripts", "gate-steps.sh"), []byte(gateSteps))
	}
	testenv.WriteExecutable(t, filepath.Join(dir, "scripts", "lint-workflows.sh"), []byte(mkGateStepTool))
	for _, name := range []string{"go", "gofmt"} {
		testenv.WriteExecutable(t, filepath.Join(bin, name), []byte(mkGateStepTool))
	}
	list := filepath.Join(t.TempDir(), "changed-files.txt")
	if err := os.WriteFile(list, []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "calls.log")
	cmd := exec.Command(makeBin, "check")
	cmd.Dir = dir
	// The fake tools come first; sh and the other utilities the scripts use come from the system.
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + dir, "FAKE_LOG=" + log,
		"MILL_TEST_REPORT_DIR=", "MILL_GATE_CHANGED_FILES=" + list}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("make check: %v\n%s", err, out)
	}
	recorded, err := os.ReadFile(log)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(out), string(recorded)
}

// mkLines returns the lines of s that start with prefix.
func mkLines(s, prefix string) []string {
	var lines []string
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, prefix) {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestMakeCheckSkipsLintWorkflowsWhenNoWorkflowInputChanged(t *testing.T) {
	out, calls := mkGateStepsRun(t, "internal/cli/cli.go\n", "")
	want := []string{"lint-workflows skipped: no change to .github/workflows/, scripts/lint-workflows.sh or the Makefile"}
	if got := mkLines(out, "lint-workflows skipped:"); !slices.Equal(got, want) {
		t.Errorf("make check printed %q, want %q:\n%s", got, want, out)
	}
	if strings.Contains(calls, "lint-workflows.sh") {
		t.Errorf("make check ran scripts/lint-workflows.sh:\n%s", calls)
	}
	if len(mkLines(calls, "gofmt ")) != 1 || len(mkLines(calls, "go vet ")) != 3 {
		t.Errorf("make check did not run gofmt once and go vet three times for a Go change:\n%s", calls)
	}
}

func TestMakeCheckSkipsFmtAndVetForADocsOnlyChange(t *testing.T) {
	out, calls := mkGateStepsRun(t, "docs/GUIDE.md\n", "")
	for _, target := range []string{"fmt", "vet", "vet-darwin"} {
		if got := mkLines(out, target+" skipped: "); len(got) != 1 {
			t.Errorf("make check printed %d %q skipped lines, want 1:\n%s", len(got), target, out)
		}
	}
	if strings.Contains(calls, "gofmt") || strings.Contains(calls, "go vet") {
		t.Errorf("make check ran gofmt or go vet for a docs-only change:\n%s", calls)
	}
	if !strings.Contains(calls, "./internal/repotest") || len(mkLines(calls, "go test ")) == 0 {
		t.Errorf("make check did not test ./internal/repotest for a docs-only change:\n%s", calls)
	}
}

func TestMakeCheckLintsWorkflowsWhenAWorkflowInputChanged(t *testing.T) {
	for _, changed := range []string{".github/workflows/check.yml\n", "Makefile\n", "docs/GUIDE.md\nMakefile\n"} {
		out, calls := mkGateStepsRun(t, changed, "")
		if strings.Contains(out, "lint-workflows skipped") || len(mkLines(calls, "lint-workflows.sh ")) != 1 {
			t.Errorf("make check with %q did not lint the workflows:\n%s\ncalls:\n%s", changed, out, calls)
		}
	}
}

func TestMakeCheckRunsEveryStepWhenTheGateStepsScriptCannotDecide(t *testing.T) {
	for name, script := range map[string]string{
		"fails after a skip": "#!/bin/sh\necho \"skip: $1: nothing\"\nexit 1\n",
		"fails":              "#!/bin/sh\nexit 3\n",
		"prints maybe":       "#!/bin/sh\necho maybe\n",
		"prints a skip late": "#!/bin/sh\necho run\necho \"skip: $1: nothing\"\n",
	} {
		out, calls := mkGateStepsRun(t, "docs/GUIDE.md\n", script)
		if strings.Contains(out, "skipped") {
			t.Errorf("gate-steps.sh that %s: make check skipped a step:\n%s", name, out)
		}
		if len(mkLines(calls, "gofmt ")) != 1 || len(mkLines(calls, "go vet ")) != 3 || len(mkLines(calls, "lint-workflows.sh ")) != 1 {
			t.Errorf("gate-steps.sh that %s: make check did not run every step:\n%s", name, calls)
		}
	}
}

func TestMakeCheckAndCIWithoutAChangedFilesListDoNotCallTheGateStepsScript(t *testing.T) {
	for _, target := range []string{"check", "ci"} {
		out := mkDryRun(t, target, "GOTESTFLAGS=-count=1")
		for _, want := range []string{
			`out=$(gofmt -l .); if [ -n "$out" ]; then echo "gofmt needed:"; echo "$out"; exit 1; fi`,
			"( go vet -tags e2e ./... )",
			"( " + darwinVet + " && " + darwinVetE2E + " )",
			"( ACTIONLINT_VERSION=v1.7.12 /bin/sh scripts/lint-workflows.sh .github/workflows )",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("make -n %s does not print %q:\n%s", target, want, out)
			}
		}
		if strings.Contains(out, "gate-steps") || strings.Contains(out, "skipped") {
			t.Errorf("make -n %s without a list calls the gate steps script:\n%s", target, out)
		}
	}
}

// mkLinkDate puts the real date into bin, a PATH of fake tools: the timing of every Makefile step
// calls it.
func mkLinkDate(t *testing.T, bin string) {
	t.Helper()
	date, err := exec.LookPath("date")
	if err != nil {
		t.Skip("date is not installed")
	}
	if err := os.Symlink(date, filepath.Join(bin, "date")); err != nil {
		t.Fatal(err)
	}
}

// mkDurSteps are the steps of make check, in order. Each prints one duration line.
var mkDurSteps = []string{"fmt", "vet", "vet-darwin", "lint-workflows", "test"}

// mkDurRun runs make target in a copy of the Makefile with a fake go that runs goScript, a fake
// gofmt and a fake gotestsum on PATH, next to the real scripts/lint-workflows.sh (the fake go acts as
// actionlint). It returns what make printed and its error.
func mkDurRun(t *testing.T, target, goScript string) (string, error) {
	t.Helper()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make is not installed")
	}
	dir, bin := t.TempDir(), t.TempDir()
	repoWriteFiles(t, dir, "Makefile", "scripts/lint-workflows.sh")
	if err := os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".github", "workflows", "w.yml"), []byte("on: push\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mkLinkDate(t, bin)
	testenv.WriteExecutable(t, filepath.Join(bin, "go"), []byte(goScript))
	testenv.WriteExecutable(t, filepath.Join(bin, "gofmt"), []byte("#!/bin/sh\nexit 0\n"))
	testenv.WriteExecutable(t, filepath.Join(bin, "gotestsum"), []byte("#!/bin/sh\nexit 0\n"))
	cmd := exec.Command(makeBin, target)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + bin, "HOME=" + dir, "MILL_TEST_REPORT_DIR="}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// mkDurCount returns how many lines of out are exactly "<step>: <N>s".
func mkDurCount(out, step string) int {
	n := 0
	for _, line := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(line, step+": "); ok && strings.HasSuffix(rest, "s") {
			digits := strings.TrimSuffix(rest, "s")
			if digits != "" && strings.Trim(digits, "0123456789") == "" {
				n++
			}
		}
	}
	return n
}

func TestMakeCheckPrintsOneDurationPerStep(t *testing.T) {
	for _, target := range []string{"check", "ci"} {
		out, err := mkDurRun(t, target, "#!/bin/sh\nexit 0\n")
		if err != nil {
			t.Fatalf("make %s: %v\n%s", target, err, out)
		}
		for _, step := range mkDurSteps {
			if got := mkDurCount(out, step); got != 1 {
				t.Errorf("make %s printed %d %q duration lines, want 1:\n%s", target, got, step, out)
			}
		}
	}
}

func TestMakeStepDurationKeepsTheFailureStatus(t *testing.T) {
	out, err := mkDurRun(t, "check", "#!/bin/sh\nexit 3\n")
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("make check with a failing go did not fail: %v\n%s", err, out)
	}
	if got := mkDurCount(out, "vet"); got != 1 {
		t.Errorf("make check printed %d vet duration lines, want 1:\n%s", got, out)
	}
	if !strings.Contains(out, "Error 3") {
		t.Errorf("make check did not fail with the status 3 of go vet:\n%s", out)
	}
}
