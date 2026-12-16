package repotest

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// embeddedModeProblem reports why the script at file is not executable, naming it name, or
// returns "" when it is. The hooks tests run embedded copies, which carry no execute bit, so
// the bit of the repository's file is checked here.
func embeddedModeProblem(name, file string) string {
	info, err := os.Stat(file)
	if err != nil {
		return err.Error()
	}
	if info.Mode()&0o111 == 0 {
		return fmt.Sprintf("%s mode %v: want executable", name, info.Mode())
	}
	return ""
}

func TestGitHubHookScriptIsExecutable(t *testing.T) {
	if p := embeddedModeProblem("github/pr.sh", filepath.Join(repoRoot(t), "hooks", "github", "pr.sh")); p != "" {
		t.Fatal(p)
	}
}

func TestBitbucketHookScriptIsExecutable(t *testing.T) {
	if p := embeddedModeProblem("bitbucket/pr.sh", filepath.Join(repoRoot(t), "hooks", "bitbucket", "pr.sh")); p != "" {
		t.Fatal(p)
	}
}

func TestNonExecutableHookScriptIsReported(t *testing.T) {
	file := filepath.Join(t.TempDir(), "pr.sh")
	if err := os.WriteFile(file, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The umask applies to WriteFile; the expected message names the exact mode.
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	got := embeddedModeProblem("github/pr.sh", file)
	if want := "github/pr.sh mode -rw-r--r--: want executable"; got != want {
		t.Errorf("problem = %q, want %q", got, want)
	}
}
