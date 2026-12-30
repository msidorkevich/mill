package repotest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gateStepsRun copies the script into a temporary repository and runs it for step. list is the
// MILL_GATE_CHANGED_FILES value: nil leaves it unset, otherwise it is the content of a list file
// ("" gives an empty one). The script runs with a PATH holding no command, which proves it uses
// only shell builtins. It returns stdout, stderr and the exit code.
func gateStepsRun(t *testing.T, step string, list *string) (string, string, int) {
	t.Helper()
	dir := t.TempDir()
	return gateStepsExec(t, dir, step, list, "")
}

// gateStepsEmptyVar passed as listPath to gateStepsExec sets MILL_GATE_CHANGED_FILES to an empty
// value, as opposed to leaving it unset.
const gateStepsEmptyVar = "\x00empty"

// gateStepsExec runs the script in dir. A non-empty listPath is the MILL_GATE_CHANGED_FILES value
// (gateStepsEmptyVar gives an empty one); otherwise list works as in gateStepsRun.
func gateStepsExec(t *testing.T, dir, step string, list *string, listPath string) (string, string, int) {
	t.Helper()
	script := filepath.Join(dir, "scripts", "gate-steps.sh")
	if err := os.MkdirAll(filepath.Dir(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, repoFile(t, "scripts/gate-steps.sh"), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"scripts/gate-steps.sh"}
	if step != "" {
		args = append(args, step)
	}
	cmd := exec.Command("sh", args...)
	cmd.Dir = dir
	// PATH holds only an empty directory, so any external command the script calls fails.
	env := []string{"PATH=" + t.TempDir()}
	switch {
	case listPath == gateStepsEmptyVar:
		env = append(env, "MILL_GATE_CHANGED_FILES=")
	case listPath != "":
		env = append(env, "MILL_GATE_CHANGED_FILES="+listPath)
	case list != nil:
		p := filepath.Join(dir, "changed.txt")
		if err := os.WriteFile(p, []byte(*list), 0o644); err != nil {
			t.Fatal(err)
		}
		env = append(env, "MILL_GATE_CHANGED_FILES="+p)
	}
	cmd.Env = env
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		code = ee.ExitCode()
	}
	return stdout.String(), stderr.String(), code
}

func gateStepsDecide(t *testing.T, step string, paths ...string) string {
	t.Helper()
	list := strings.Join(paths, "\n") + "\n"
	out, errOut, code := gateStepsRun(t, step, &list)
	if code != 0 {
		t.Fatalf("%s %v: exit %d, stderr %q", step, paths, code, errOut)
	}
	if strings.Count(out, "\n") != 1 {
		t.Fatalf("%s %v: want exactly one line, got %q", step, paths, out)
	}
	return strings.TrimSuffix(out, "\n")
}

func gateStepsWant(t *testing.T, got, want string) {
	t.Helper()
	if want == "run" && got != "run" || want == "skip" && !strings.HasPrefix(got, "skip: ") {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestGateStepsGoOnlyChangeSkipsWorkflowLint(t *testing.T) {
	got := gateStepsDecide(t, "lint-workflows", "internal/cli/cli.go")
	gateStepsWant(t, got, "skip")
	if !strings.Contains(got, "lint-workflows") {
		t.Errorf("reason %q does not name the step", got)
	}
}

func TestGateStepsWorkflowChangeRunsWorkflowLint(t *testing.T) {
	for _, p := range []string{".github/workflows/check.yml", "scripts/lint-workflows.sh", "Makefile"} {
		gateStepsWant(t, gateStepsDecide(t, "lint-workflows", "internal/cli/cli.go", p), "run")
	}
}

func TestGateStepsDocsOnlyChangeSkipsFmtAndVet(t *testing.T) {
	for _, step := range []string{"fmt", "vet"} {
		got := gateStepsDecide(t, step, "docs/GUIDE.md", "README.md", "CLAUDE.md", "AUDIT.md", ".mill/x.json")
		gateStepsWant(t, got, "skip")
		if !strings.Contains(got, step) {
			t.Errorf("reason %q does not name the step", got)
		}
	}
}

func TestGateStepsGoChangeRunsFmtAndVet(t *testing.T) {
	for _, step := range []string{"fmt", "vet"} {
		for _, p := range []string{"internal/cli/cli.go", "docs/example/main.go", "go.mod", "Makefile"} {
			gateStepsWant(t, gateStepsDecide(t, step, "docs/GUIDE.md", "README.md", p), "run")
		}
	}
}

func TestGateStepsRunsEverythingWithoutAList(t *testing.T) {
	empty, blank := "", "\n\n"
	for _, step := range []string{"fmt", "vet", "lint-workflows"} {
		for name, list := range map[string]*string{"unset": nil, "empty": &empty, "blank": &blank} {
			out, errOut, code := gateStepsRun(t, step, list)
			if code != 0 || out != "run\n" {
				t.Errorf("%s with %s list: got %q exit %d stderr %q, want run", step, name, out, code, errOut)
			}
		}
		out, errOut, code := gateStepsExec(t, t.TempDir(), step, nil, gateStepsEmptyVar)
		if code != 0 || out != "run\n" {
			t.Errorf("%s with MILL_GATE_CHANGED_FILES empty: got %q exit %d stderr %q, want run", step, out, code, errOut)
		}
		dir := t.TempDir()
		out, _, code = gateStepsExec(t, dir, step, nil, filepath.Join(dir, "missing.txt"))
		if code != 0 || out != "run\n" {
			t.Errorf("%s with missing list: got %q exit %d, want run", step, out, code)
		}
	}
}

func TestGateStepsRejectsAnUnknownStep(t *testing.T) {
	for _, step := range []string{"bogus", ""} {
		out, errOut, code := gateStepsRun(t, step, nil)
		if code == 0 || out != "" || !strings.Contains(errOut, "usage:") {
			t.Errorf("step %q: got %q exit %d stderr %q, want usage error", step, out, code, errOut)
		}
	}
}

func TestGateStepsFailsOnAnUnreadableList(t *testing.T) {
	dir := t.TempDir()
	// A directory exists but cannot be read as a list; -f is false, so use an unreadable file.
	p := filepath.Join(dir, "list.txt")
	if err := os.WriteFile(p, []byte("docs/a.md\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(p); err == nil {
		f.Close()
		t.Skip("file permissions are not enforced (running as root)")
	}
	_, _, code := gateStepsExec(t, dir, "fmt", nil, p)
	if code == 0 {
		t.Error("an unreadable list must fail, got exit 0")
	}
}
