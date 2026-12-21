package repotest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// gatePkgsFiles is the temporary repository the script runs in.
var gatePkgsFiles = []string{
	"go.mod",
	"cmd/mill/main.go",
	"internal/cli/cli.go",
	"internal/gate/gate.go",
	"internal/gate/testdata/x.json",
	"internal/gate/testdata/src/fixture.go",
	"internal/repotest/doc.go",
	"internal/scenario/scenario_test.go",
	"internal/store/x.go",
	"internal/store/sql/schema.sql",
	"tools/go.mod",
	"tools/gen/gen.go",
	"docs/example/main.go",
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
		gatePkgsWrite(t, filepath.Join(dir, f), "")
	}
	script, err := os.ReadFile(filepath.Join(repoRoot(t), "scripts", "gate-pkgs.sh"))
	if err != nil {
		t.Fatal(err)
	}
	gatePkgsWrite(t, filepath.Join(dir, "scripts", "gate-pkgs.sh"), string(script))
	return dir
}

// gatePkgsList writes a changed files list and returns its path.
func gatePkgsList(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "changed-files.txt")
	gatePkgsWrite(t, path, body)
	return path
}

// gatePkgsRun runs the script in dir with env added to PATH and returns what it prints.
func gatePkgsRun(t *testing.T, dir string, env ...string) string {
	t.Helper()
	cmd := exec.Command("sh", "scripts/gate-pkgs.sh")
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("gate-pkgs.sh: %v\n%s", err, stderr.String())
	}
	return string(out)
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
	dir := gatePkgsTree(t)
	tests := []struct{ list, want string }{
		// The dependents of the package are not printed.
		{"internal/store/x.go\n", "./internal/store"},
		{"internal/store/x.go", "./internal/store"},
		{"internal/scenario/scenario_test.go\n", "./internal/scenario"},
		{"internal/gate/testdata/x.json\n", "./internal/gate"},
		{"internal/gate/testdata/src/fixture.go\n", "./internal/gate"},
		{"internal/store/sql/schema.sql\n", "./internal/store"},
		{"internal/store/deleted/gone.go\n", "./internal/store"},
		{"internal/store/x.go\ninternal/cli/cli.go\ninternal/store/sql/schema.sql\n", "./internal/cli ./internal/store"},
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

// gatePkgsMake runs a target of the Makefile in a temporary repository with a fake go and
// gotestsum, and returns the arguments of the last test run.
func gatePkgsMake(t *testing.T, target string, withScript bool) string {
	t.Helper()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make is not installed")
	}
	dir, bin := gatePkgsTree(t), t.TempDir()
	makefile, err := os.ReadFile(filepath.Join(repoRoot(t), "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	gatePkgsWrite(t, filepath.Join(dir, "Makefile"), string(makefile))
	if !withScript {
		if err := os.Remove(filepath.Join(dir, "scripts", "gate-pkgs.sh")); err != nil {
			t.Fatal(err)
		}
	}
	const fake = "#!/bin/sh\ncase $1 in vet) exit 0 ;; esac\necho \"$*\" > argv.log\n"
	testenv.WriteExecutable(t, filepath.Join(bin, "go"), []byte(fake))
	testenv.WriteExecutable(t, filepath.Join(bin, "gotestsum"), []byte(fake))
	testenv.WriteExecutable(t, filepath.Join(bin, "gofmt"), []byte("#!/bin/sh\nexit 0\n"))
	cmd := exec.Command(makeBin, target, "GOTESTFLAGS=-count=1")
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + dir,
		"MILL_TEST_REPORT_DIR=", "MILL_GATE_CHANGED_FILES=" + gatePkgsList(t, "internal/store/x.go\n")}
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
		{"test", " -count=1 ./internal/store"},
		{"check", " -count=1 ./internal/store"},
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
