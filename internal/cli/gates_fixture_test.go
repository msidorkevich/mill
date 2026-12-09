package cli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// runHeldCheck runs check the way schedPlan joins a barrier to a task's own check, in a
// directory where that own check passes, and returns its exit code.
func runHeldCheck(t *testing.T, check string) int {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "q.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", check+"; test -f q.txt")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	if err != nil {
		t.Fatalf("run the check: %v\n%s", err, out)
	}
	return 0
}

func TestBarrierGiveUpFailsTheCheck(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	check := g.hold("q")
	// The barrier gives up at once when its directory is gone: the check must fail, though
	// what runs after the barrier passes.
	if err := os.RemoveAll(g.dir); err != nil {
		t.Fatal(err)
	}
	if code := runHeldCheck(t, check); code == 0 {
		t.Fatal("a barrier that gave up without a release passed the check")
	}
}

func TestReleasedBarrierPassesTheCheck(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	g.release(t, "q")
	if code := runHeldCheck(t, g.hold("q")); code != 0 {
		t.Fatalf("a released barrier failed the check: exit %d", code)
	}
}
