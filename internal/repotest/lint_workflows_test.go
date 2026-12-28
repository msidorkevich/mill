package repotest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const lintFixtures = "internal/repotest/testdata/lint-workflows/"

// lintRun runs scripts/lint-workflows.sh on a directory holding the given repository files (copied
// flat) and returns its output and error. The script runs in a temporary directory with the real go,
// so go.mod of the repository is out of reach; the module cache holds actionlint after the first run.
func lintRun(t *testing.T, version string, files ...string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	repoWriteFiles(t, dir, "scripts/lint-workflows.sh")
	wf := filepath.Join(dir, "wf")
	if err := os.Mkdir(wf, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(wf, filepath.Base(f)), repoFile(t, f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("sh", "scripts/lint-workflows.sh", "wf")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "ACTIONLINT_VERSION="+version)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func makefileActionlintVersion(t *testing.T) string {
	t.Helper()
	for _, line := range strings.Split(string(repoFile(t, "Makefile")), "\n") {
		if v, ok := strings.CutPrefix(line, "ACTIONLINT_VERSION = "); ok {
			return strings.TrimSpace(v)
		}
	}
	t.Fatal("Makefile does not set ACTIONLINT_VERSION")
	return ""
}

func TestLintWorkflowsFailsOnUnquotedColonInRunLine(t *testing.T) {
	out, err := lintRun(t, makefileActionlintVersion(t), lintFixtures+"invalid/check.yml")
	if err == nil {
		t.Fatalf("lint passed on the finding-318 fixture:\n%s", out)
	}
	if !strings.Contains(out, "wf/check.yml:9:") {
		t.Errorf("output does not name the file and line (wf/check.yml:9:):\n%s", out)
	}
}

func TestLintWorkflowsPassesValidWorkflow(t *testing.T) {
	if out, err := lintRun(t, makefileActionlintVersion(t), lintFixtures+"valid/ok.yml"); err != nil {
		t.Fatalf("lint failed on a valid workflow: %v\n%s", err, out)
	}
}

func TestLintWorkflowsPassesTheRepositoryCheckWorkflow(t *testing.T) {
	if out, err := lintRun(t, makefileActionlintVersion(t), ".github/workflows/check.yml"); err != nil {
		t.Fatalf("lint failed on check.yml: %v\n%s", err, out)
	}
}

func TestLintWorkflowsFailsWhenActionlintCannotBeBuilt(t *testing.T) {
	out, err := lintRun(t, "v0.0.0-no-such-version", lintFixtures+"valid/ok.yml")
	if err == nil {
		t.Fatalf("lint reported success though actionlint could not run:\n%s", out)
	}
}

func TestLintWorkflowsFailsWithoutWorkflowFiles(t *testing.T) {
	out, err := lintRun(t, makefileActionlintVersion(t))
	if err == nil {
		t.Fatalf("lint passed on a directory without workflow files:\n%s", out)
	}
	if !strings.Contains(out, "no *.yml") {
		t.Errorf("output does not say why:\n%s", out)
	}
}

func TestLintWorkflowsNamesTheSkippedShellcheckPass(t *testing.T) {
	// PATH holds go (a symlink) and the basic tools, but no shellcheck.
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(goBin, filepath.Join(bin, "go")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	repoWriteFiles(t, dir, "scripts/lint-workflows.sh")
	if err := os.WriteFile(filepath.Join(dir, "ok.yml"), repoFile(t, lintFixtures+"valid/ok.yml"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "scripts/lint-workflows.sh", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin", "ACTIONLINT_VERSION="+makefileActionlintVersion(t))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("lint failed: %v\n%s", err, out)
	}
	if shellcheckInSystemDirs() {
		t.Skip("shellcheck is in /usr/bin or /bin")
	}
	if !strings.Contains(string(out), "shellcheck pass") {
		t.Errorf("output does not say the shellcheck pass was skipped:\n%s", out)
	}
}

func shellcheckInSystemDirs() bool {
	for _, d := range []string{"/usr/bin", "/bin"} {
		if _, err := os.Stat(filepath.Join(d, "shellcheck")); err == nil {
			return true
		}
	}
	return false
}

func TestLintWorkflowsNeedsNoNetworkWhenActionlintIsCached(t *testing.T) {
	version := makefileActionlintVersion(t)
	// Fill the module cache (the first run may fetch), then lint with a proxy nobody listens on.
	if out, err := lintRun(t, version, lintFixtures+"valid/ok.yml"); err != nil {
		t.Fatalf("lint failed on a valid workflow: %v\n%s", err, out)
	}
	dir := t.TempDir()
	repoWriteFiles(t, dir, "scripts/lint-workflows.sh")
	if err := os.WriteFile(filepath.Join(dir, "ok.yml"), repoFile(t, lintFixtures+"valid/ok.yml"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "scripts/lint-workflows.sh", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "ACTIONLINT_VERSION="+version, "GOPROXY=http://127.0.0.1:1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("lint needed the network though actionlint is cached: %v\n%s", err, out)
	}
}
