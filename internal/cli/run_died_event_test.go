package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
)

func TestRunDiedEventDeliveredOnceAcrossCommands(t *testing.T) {
	t.Parallel()
	out := filepath.Join(t.TempDir(), "events")
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "on_event = '''cat >/dev/null; echo \"$MILL_HOOK_EVENT\" >> '"+out+"''''\n")
	if r := run(t, root, nil, "init"); r.code != ExitOK { // starts on_event delivery
		t.Fatalf("init: %+v", r)
	}
	lock := "4242\ngoal=g1\nrun=r-1\nlog=" + filepath.Join(t.TempDir(), "none.log") + "\n"
	if err := os.WriteFile(project.PathsAt(root).RunLock, []byte(lock), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if r := run(t, root, nil, "init"); r.code != ExitOK {
			t.Fatalf("init: %+v", r)
		}
	}
	var died int
	for _, l := range readLines(t, out) {
		if l == "run_died" {
			died++
		}
	}
	if died != 1 {
		t.Fatalf("run_died hook ran %d times, want 1; lines %v", died, readLines(t, out))
	}
}
