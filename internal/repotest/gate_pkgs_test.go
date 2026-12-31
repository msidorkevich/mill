package repotest

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// gatePkgsFiles is the temporary repository the script runs in, as path and content. internal/cli
// imports internal/needs, internal/tui imports it only from a test file and nothing imports
// internal/store. The files under testdata, the nested module tools and the empty x.json and
// schema.sql are no packages of the module.
var gatePkgsFiles = []struct{ path, body string }{
	{"go.mod", "module example.com/mill\n\ngo 1.21\n"},
	{"cmd/mill/main.go", "package main\n\nfunc main() {}\n"},
	{"internal/cli/cli.go", "package cli\n\nimport _ \"example.com/mill/internal/needs\"\n"},
	{"internal/needs/x.go", "package needs\n"},
	{"internal/tui/tui.go", "package tui\n"},
	{"internal/tui/tui_test.go", "package tui\n\nimport _ \"example.com/mill/internal/needs\"\n"},
	{"internal/gate/gate.go", "package gate\n"},
	{"internal/gate/testdata/x.json", ""},
	{"internal/gate/testdata/src/fixture.go", "package fixture\n\nimport _ \"example.com/mill/internal/store\"\n"},
	{"internal/repotest/doc.go", "package repotest\n"},
	{"internal/scenario/scenario_test.go", "package scenario\n"},
	{"internal/store/x.go", "package store\n"},
	{"internal/store/sql/schema.sql", ""},
	{"tools/go.mod", "module example.com/tools\n\ngo 1.21\n"},
	{"tools/gen/gen.go", "package main\n\nimport _ \"example.com/mill/internal/store\"\n\nfunc main() {}\n"},
	{"docs/example/main.go", "package main\n\nfunc main() {}\n"},
}

// gatePkgsGoEnv returns the environment of the real go the script runs: the local toolchain, no
// proxy, and a cache and GOPATH under a temporary directory, so no network or user cache is used.
func gatePkgsGoEnv(t *testing.T) []string {
	t.Helper()
	tmp := t.TempDir()
	return []string{"GOTOOLCHAIN=local", "GOPROXY=off", "GOFLAGS=-mod=mod", "GOENV=off",
		"GOCACHE=" + filepath.Join(tmp, "cache"), "GOPATH=" + filepath.Join(tmp, "gopath")}
}

// gatePkgsRealGo returns the path of the real go, found before a fake one is put on PATH.
func gatePkgsRealGo(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go is not installed")
	}
	return path
}

func gatePkgsWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// gatePkgsTree returns a temporary repository holding gatePkgsFiles and a copy of the script.
func gatePkgsTree(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, f := range gatePkgsFiles {
		gatePkgsWrite(t, filepath.Join(dir, f.path), f.body)
	}
	script := repoFile(t, "scripts/gate-pkgs.sh")
	gatePkgsWrite(t, filepath.Join(dir, "scripts", "gate-pkgs.sh"), string(script))
	contracts := repoFile(t, "scripts/contract-tests.txt")
	gatePkgsWrite(t, filepath.Join(dir, "scripts", "contract-tests.txt"), string(contracts))
	return dir
}

// gatePkgsList writes a changed files list and returns its path.
func gatePkgsList(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "changed-files.txt")
	gatePkgsWrite(t, path, body)
	return path
}

// gatePkgsRun runs the script in dir with env added to PATH and the go environment, and returns
// what it prints.
func gatePkgsRun(t *testing.T, dir string, env ...string) string {
	t.Helper()
	out, _ := gatePkgsRunPath(t, dir, os.Getenv("PATH"), env...)
	return out
}

// gatePkgsRunPath runs the script in dir with PATH path, the go environment and env, and returns
// what it prints on stdout and stderr. It fails the test when the script fails.
func gatePkgsRunPath(t *testing.T, dir, path string, env ...string) (string, string) {
	t.Helper()
	cmd := exec.Command("sh", "scripts/gate-pkgs.sh")
	cmd.Dir = dir
	cmd.Env = append(append([]string{"PATH=" + path}, gatePkgsGoEnv(t)...), env...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("gate-pkgs.sh: %v\n%s", err, stderr.String())
	}
	return string(out), stderr.String()
}

func TestGatePkgsPrintsEverythingWithoutAList(t *testing.T) {
	dir := gatePkgsTree(t)
	// A slice, not a map: the reads keep one order (see doc.go).
	for _, tt := range []struct {
		name string
		env  []string
	}{
		{"unset", nil},
		{"empty", []string{"MILL_GATE_CHANGED_FILES="}},
		{"missing", []string{"MILL_GATE_CHANGED_FILES=" + filepath.Join(dir, "no-such-list")}},
		{"pathless", []string{"MILL_GATE_CHANGED_FILES=" + gatePkgsList(t, "")}},
	} {
		if got := gatePkgsRun(t, dir, tt.env...); got != "./...\n" {
			t.Errorf("%s list: printed %q, want ./...", tt.name, got)
		}
	}
}

func TestGatePkgsPrintsThePackagesOfTheChangedFiles(t *testing.T) {
	gatePkgsRealGo(t)
	dir := gatePkgsTree(t)
	tests := []struct{ list, want string }{
		// Nothing in the module imports internal/store: the testdata package and the nested module
		// tools that do are not packages of the module.
		{"internal/store/x.go\n", "./internal/store"},
		{"internal/store/x.go", "./internal/store"},
		{"internal/scenario/scenario_test.go\n", "./internal/scenario"},
		{"internal/gate/testdata/x.json\n", "./internal/gate"},
		{"internal/gate/testdata/src/fixture.go\n", "./internal/gate"},
		{"internal/store/sql/schema.sql\n", "./internal/store"},
		{"internal/store/deleted/gone.go\n", "./internal/store"},
		{"internal/store/x.go\ninternal/cli/cli.go\ninternal/store/sql/schema.sql\n", "./internal/cli ./internal/store"},
		// The direct importers of the package are printed, including internal/tui, which imports
		// internal/needs only from a test file.
		{"internal/needs/x.go\n", "./internal/cli ./internal/needs ./internal/tui"},
		{"internal/needs/x.go\ninternal/store/x.go\n", "./internal/cli ./internal/needs ./internal/store ./internal/tui"},
		{"docs/GUIDE.md\nREADME.md\nCLAUDE.md\nAUDIT.md\n.mill/config.toml\n", "./internal/repotest"},
		{"docs/example/main.go\n", "./internal/repotest"},
		{".gitignore\n", "./internal/repotest"},
		{"tools/gen/gen.go\n", "./internal/repotest"},
		{"docs/GUIDE.md\ncmd/mill/main.go\n", "./cmd/mill ./internal/repotest"},
		{"go.mod\n", "./..."},
		{"go.sum\n", "./..."},
		{"Makefile\n", "./..."},
		{"scripts/stress.sh\n", "./..."},
		{".github/workflows/check.yml\n", "./..."},
		{"internal/store/x.go\nMakefile\n", "./..."},
	}
	for _, tt := range tests {
		got := gatePkgsRun(t, dir, "MILL_GATE_CHANGED_FILES="+gatePkgsList(t, tt.list))
		if got != tt.want+"\n" {
			t.Errorf("list %q: printed %q, want %q", tt.list, got, tt.want)
		}
	}
}

func TestGatePkgsPrintsEverythingWhenGoListFails(t *testing.T) {
	dir, bin := gatePkgsTree(t), t.TempDir()
	testenv.WriteExecutable(t, filepath.Join(bin, "go"), []byte("#!/bin/sh\necho 'go: no module' >&2\nexit 1\n"))
	out, stderr := gatePkgsRunPath(t, dir, bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"MILL_GATE_CHANGED_FILES="+gatePkgsList(t, "internal/needs/x.go\n"))
	if out != "./...\n" {
		t.Errorf("printed %q when go list fails, want ./...", out)
	}
	if lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n"); stderr == "" || len(lines) != 1 ||
		!strings.Contains(stderr, "go list") {
		t.Errorf("stderr is %q when go list fails, want a one-line reason naming go list", stderr)
	}
}

// gatePkgsFakeGo is a fake go that answers go list with the real go at realGo and runs body for
// every other call.
func gatePkgsFakeGo(realGo, body string) []byte {
	return []byte("#!/bin/sh\ncase $1 in list) exec '" + realGo + "' \"$@\" ;; esac\n" + body)
}

// gatePkgsMake runs a target of the Makefile in a temporary repository with a fake go and
// gotestsum, and returns the arguments of the last test run.
func gatePkgsMake(t *testing.T, target string, withScript bool) string {
	t.Helper()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make is not installed")
	}
	realGo := gatePkgsRealGo(t)
	dir, bin := gatePkgsTree(t), t.TempDir()
	makefile := repoFile(t, "Makefile")
	gatePkgsWrite(t, filepath.Join(dir, "Makefile"), string(makefile))
	// check and ci lint the workflows first; the fake go answers the go run of actionlint.
	lint := repoFile(t, "scripts/lint-workflows.sh")
	gatePkgsWrite(t, filepath.Join(dir, "scripts", "lint-workflows.sh"), string(lint))
	gatePkgsWrite(t, filepath.Join(dir, ".github", "workflows", "check.yml"), "on: push\n")
	if !withScript {
		if err := os.Remove(filepath.Join(dir, "scripts", "gate-pkgs.sh")); err != nil {
			t.Fatal(err)
		}
	}
	const fake = "case $1 in vet) exit 0 ;; esac\necho \"$*\" > argv.log\n"
	testenv.WriteExecutable(t, filepath.Join(bin, "go"), gatePkgsFakeGo(realGo, fake))
	testenv.WriteExecutable(t, filepath.Join(bin, "gotestsum"), []byte("#!/bin/sh\n"+fake))
	testenv.WriteExecutable(t, filepath.Join(bin, "gofmt"), []byte("#!/bin/sh\nexit 0\n"))
	cmd := exec.Command(makeBin, target, "GOTESTFLAGS=-count=1")
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + dir,
		"MILL_TEST_REPORT_DIR=", "MILL_GATE_CHANGED_FILES=" + gatePkgsList(t, "internal/store/x.go\n")}
	cmd.Env = append(cmd.Env, gatePkgsGoEnv(t)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make %s: %v\n%s", target, err, out)
	}
	argv, err := os.ReadFile(filepath.Join(dir, "argv.log"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(argv))
}

func TestGatePkgsScopesMakeTestAndCheckButNotCI(t *testing.T) {
	for _, tt := range []struct{ target, want string }{
		{"test", " -tags e2e -count=1 ./internal/store"},
		{"check", " -tags e2e -count=1 ./internal/store"},
		{"ci", " -tags e2e -count=1 ./..."},
	} {
		if got := gatePkgsMake(t, tt.target, true); !strings.HasSuffix(got, tt.want) {
			t.Errorf("make %s ran the tests with %q, want it to end in %q", tt.target, got, tt.want)
		}
	}
}

func TestGatePkgsMakeTestRunsEverythingWhenTheScriptFails(t *testing.T) {
	if got := gatePkgsMake(t, "test", false); !strings.HasSuffix(got, " -count=1 ./...") {
		t.Errorf("make test without the script ran the tests with %q, want ./...", got)
	}
}

// gatePkgsCalls runs make test in a temporary repository, with changed as MILL_GATE_CHANGED_FILES
// (unset when empty), and returns the calls the fake go and gotestsum logged and the make output.
// Each logged call is its arguments; a go test with -run exits with runExit. withList false removes
// scripts/contract-tests.txt.
func gatePkgsCalls(t *testing.T, changed, runExit string, withList bool) ([]string, string, error) {
	t.Helper()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make is not installed")
	}
	realGo := gatePkgsRealGo(t)
	dir, bin := gatePkgsTree(t), t.TempDir()
	gatePkgsWrite(t, filepath.Join(dir, "Makefile"), string(repoFile(t, "Makefile")))
	if !withList {
		if err := os.Remove(filepath.Join(dir, "scripts", "contract-tests.txt")); err != nil {
			t.Fatal(err)
		}
	}
	const fake = `case $1 in vet) exit 0 ;; esac
echo "$*" >> calls.log
case " $* " in *" -run "*) exit "$RUN_EXIT" ;; esac
exit 0
`
	testenv.WriteExecutable(t, filepath.Join(bin, "go"), gatePkgsFakeGo(realGo, fake))
	testenv.WriteExecutable(t, filepath.Join(bin, "gotestsum"), []byte("#!/bin/sh\n"+fake))
	testenv.WriteExecutable(t, filepath.Join(bin, "gofmt"), []byte("#!/bin/sh\nexit 0\n"))
	cmd := exec.Command(makeBin, "test", "GOTESTFLAGS=-count=1")
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + dir,
		"MILL_TEST_REPORT_DIR=", "RUN_EXIT=" + runExit}
	cmd.Env = append(cmd.Env, gatePkgsGoEnv(t)...)
	if changed != "" {
		cmd.Env = append(cmd.Env, "MILL_GATE_CHANGED_FILES="+gatePkgsList(t, changed))
	}
	out, err := cmd.CombinedOutput()
	logged, readErr := os.ReadFile(filepath.Join(dir, "calls.log"))
	if readErr != nil && err == nil {
		t.Fatal(readErr)
	}
	return strings.Split(strings.TrimSuffix(string(logged), "\n"), "\n"), string(out), err
}

func TestGatePkgsMakeTestRunsTheImportersWithoutCountingGoList(t *testing.T) {
	calls, out, err := gatePkgsCalls(t, "internal/needs/x.go\n", "0", true)
	if err != nil {
		t.Fatalf("make test: %v\n%s", err, out)
	}
	for _, call := range calls {
		if strings.HasPrefix(call, "list") {
			t.Errorf("the go list of gate-pkgs.sh was logged as a test run: %q", call)
		}
	}
	if want := " -count=1 ./internal/cli ./internal/needs ./internal/tui"; len(calls) == 0 ||
		!strings.HasSuffix(calls[len(calls)-1], want) {
		t.Errorf("make test did not end with a run ending in %q; calls:\n%s", want, strings.Join(calls, "\n"))
	}
}

func TestGatePkgsRunsEachContractTestInItsPackage(t *testing.T) {
	calls, out, err := gatePkgsCalls(t, "internal/store/x.go\n", "0", true)
	if err != nil {
		t.Fatalf("make test: %v\n%s", err, out)
	}
	for _, want := range []string{
		"test -count=1 -run ^(TestJSONDocumentFields|TestEveryJSONCommandPrintsItsSchema)$ ./internal/cli",
		"test -count=1 -run ^TestJSONDocumentFields$ ./internal/hook",
		"test -count=1 -run ^TestSchemasAreValidJSON$ ./internal/prompt",
		"test -count=1 -run ^TestValidateJSONAcceptsMillOutputSchemas$ ./internal/runner",
		"test -count=1 -run ^(TestRepositoryDocLinks|TestNoTestWritesExecutablesWithOsWriteFile|TestEveryWrittenEventKindIsDeclared|TestNoGoCodeRunsGradleStop|TestToolchainDetectionOnlyInProfile|TestContractListNamesTestsThatExistInTheirPackages|TestCacheInputsConfigDoctorAndRepotestTestsReadNothingThatDiffersPerWorktree|TestScopedGateRunsEveryRepositoryScan)$ ./internal/repotest",
	} {
		if !slices.Contains(calls, want) {
			t.Errorf("scoped make test did not run %q; calls:\n%s", want, strings.Join(calls, "\n"))
		}
	}
}

func TestGatePkgsSkipsContractTestsWhenEveryPackageRuns(t *testing.T) {
	for _, tt := range []struct{ name, changed string }{
		{"unscoped", ""},
		{"script falls back to every package", "Makefile\n"},
	} {
		calls, out, err := gatePkgsCalls(t, tt.changed, "0", true)
		if err != nil {
			t.Fatalf("%s: make test: %v\n%s", tt.name, err, out)
		}
		for _, call := range calls {
			if strings.Contains(call, " -run ") {
				t.Errorf("%s: make test ran a contract test again: %q", tt.name, call)
			}
		}
		if len(calls) == 0 || !strings.HasSuffix(calls[len(calls)-1], " ./...") {
			t.Errorf("%s: make test did not run every package; calls:\n%s", tt.name, strings.Join(calls, "\n"))
		}
	}
}

func TestGatePkgsFailsWhenAContractTestFails(t *testing.T) {
	calls, out, err := gatePkgsCalls(t, "internal/store/x.go\n", "1", true)
	if err == nil {
		t.Fatalf("make test passed although a contract test failed; calls:\n%s\n%s", strings.Join(calls, "\n"), out)
	}
}

func TestGatePkgsFailsWhenTheContractListIsMissing(t *testing.T) {
	if _, out, err := gatePkgsCalls(t, "internal/store/x.go\n", "0", false); err == nil {
		t.Fatalf("make test passed without scripts/contract-tests.txt:\n%s", out)
	}
}
