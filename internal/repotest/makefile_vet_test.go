package repotest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// mkVetRun runs make -n target in a temporary module holding the Makefile and the scripts, with a
// changed files list naming internal/store/x.go when scoped, then runs the commands make printed
// with a fake go on PATH: a go list runs listCmd (a shell command), any other go command prints its
// arguments. It returns what those commands printed.
func mkVetRun(t *testing.T, target string, scoped bool, listCmd string) string {
	t.Helper()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make is not installed")
	}
	dir := gatePkgsTree(t)
	repoWriteFiles(t, dir, "Makefile")
	fakeBin := t.TempDir()
	fake := "#!/bin/sh\nif [ \"$1\" = list ]; then " + listCmd + "; fi\necho \"go $*\"\n"
	gatePkgsWrite(t, filepath.Join(fakeBin, "go"), fake)
	if err := os.Chmod(filepath.Join(fakeBin, "go"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := append([]string{"PATH=" + fakeBin + ":" + os.Getenv("PATH"), "HOME=" + t.TempDir()}, gatePkgsGoEnv(t)...)
	if scoped {
		env = append(env, "MILL_GATE_CHANGED_FILES="+gatePkgsList(t, "internal/store/x.go\n"))
	}
	cmd := exec.Command(makeBin, "-n", target)
	cmd.Dir = dir
	cmd.Env = env
	printed, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("make -n %s: %v\n%s", target, err, printed)
	}
	run := exec.Command("sh", "-c", string(printed))
	run.Dir = dir
	run.Env = env
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("running the commands of make -n %s: %v\n%s", target, err, out)
	}
	return string(out)
}

// mkVetRealList is a go list command that runs the real go.
func mkVetRealList(t *testing.T) string {
	return "exec " + gatePkgsRealGo(t) + " \"$@\""
}

func TestMakeVetNamesThePackagesOfTheChangedFilesInTheGate(t *testing.T) {
	list := mkVetRealList(t)
	out := mkVetRun(t, "vet", true, list)
	if !strings.Contains(out, "go vet -tags e2e ./internal/store") || strings.Contains(out, "./...") {
		t.Errorf("make vet does not vet only the changed packages:\n%s", out)
	}
	out = mkVetRun(t, "vet-darwin", true, list)
	for _, want := range []string{"go vet ./internal/store", "go vet -tags e2e ./internal/store"} {
		if !strings.Contains(out, want) {
			t.Errorf("make vet-darwin does not run %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "./...") {
		t.Errorf("make vet-darwin vets ./...:\n%s", out)
	}
}

func TestMakeVetCoversEveryPackageWithoutAChangedFilesList(t *testing.T) {
	list := mkVetRealList(t)
	if out := mkVetRun(t, "vet", false, list); !strings.Contains(out, "go vet -tags e2e ./...") {
		t.Errorf("make vet does not vet ./...:\n%s", out)
	}
	out := mkVetRun(t, "vet-darwin", false, list)
	for _, want := range []string{"go vet ./...", "go vet -tags e2e ./..."} {
		if !strings.Contains(out, want) {
			t.Errorf("make vet-darwin does not run %q:\n%s", want, out)
		}
	}
	if strings.Contains(mkDryRun(t, "vet"), "gate-pkgs") {
		t.Error("make -n vet without a list runs the gate script")
	}
}

func TestMakeVetCoversEveryPackageWhenTheGateScriptFails(t *testing.T) {
	for _, target := range []string{"vet", "vet-darwin"} {
		// A go list that fails makes the script fail.
		out := mkVetRun(t, target, true, "exit 1")
		if !strings.Contains(out, "go vet -tags e2e ./...") || strings.Contains(out, "internal/store") {
			t.Errorf("a failing gate script does not make %s vet ./...:\n%s", target, out)
		}
	}
}

// The two darwin vets the Makefile runs, with and without the e2e build tag.
const (
	darwinVet    = "GOOS=darwin CGO_ENABLED=0 go vet ./..."
	darwinVetE2E = "GOOS=darwin CGO_ENABLED=0 go vet -tags e2e ./..."
)

func TestMakeVetDarwinVetsWithAndWithoutTheE2ETag(t *testing.T) {
	out := mkDryRun(t, "vet-darwin")
	for _, want := range []string{darwinVet, darwinVetE2E} {
		if !strings.Contains(out, want) {
			t.Errorf("make vet-darwin does not run %q:\n%s", want, out)
		}
	}
}

func TestMakeCheckAndCIRunTheDarwinVet(t *testing.T) {
	for _, target := range []string{"check", "ci"} {
		out := mkDryRun(t, target, "GOTESTFLAGS=-count=1")
		for _, want := range []string{darwinVet, darwinVetE2E} {
			if !strings.Contains(out, want) {
				t.Errorf("make %s does not run %q:\n%s", target, want, out)
			}
		}
	}
}
