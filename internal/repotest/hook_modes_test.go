package repotest

import (
	"fmt"
	"testing"
)

// gitModeProblem reports why the script named name, which git records with mode (from
// repoGitModes), is not executable, or returns "" when it is. The hooks tests run embedded
// copies, which carry no execute bit, so the bit of the repository's file is checked here.
func gitModeProblem(name, mode string) string {
	if mode != "100755" {
		return fmt.Sprintf("%s mode %s: want executable (100755); run chmod +x %s and git add it", name, mode, name)
	}
	return ""
}

// executableProblem checks that git records the repository file name as executable. Failures
// end the test.
func executableProblem(t *testing.T, name string) string {
	t.Helper()
	modes, err := repoGitModes(name)
	if err != nil {
		t.Fatal(err)
	}
	return gitModeProblem(name, modes[name])
}

func TestGitHubHookScriptIsExecutable(t *testing.T) {
	if p := executableProblem(t, "hooks/github/pr.sh"); p != "" {
		t.Fatal(p)
	}
}

func TestBitbucketHookScriptIsExecutable(t *testing.T) {
	if p := executableProblem(t, "hooks/bitbucket/pr.sh"); p != "" {
		t.Fatal(p)
	}
}

func TestForgejoHookScriptIsExecutable(t *testing.T) {
	if p := executableProblem(t, "hooks/forgejo/pr.sh"); p != "" {
		t.Fatal(p)
	}
}

func TestNonExecutableHookScriptIsReported(t *testing.T) {
	got := gitModeProblem("hooks/github/pr.sh", "100644")
	if want := "hooks/github/pr.sh mode 100644: want executable (100755); run chmod +x hooks/github/pr.sh and git add it"; got != want {
		t.Errorf("problem = %q, want %q", got, want)
	}
}
