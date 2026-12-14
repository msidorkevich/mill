package cli

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/syncer"
)

// baseConflictCLIMoveBase pushes a main commit that writes a.txt differently from g2/a, so the
// published g2/a conflicts with the moved base branch.
func baseConflictCLIMoveBase(t *testing.T, bare string) {
	t.Helper()
	f := forge(t, bare)
	forgeCommit(t, f, "a.txt", "someone else's a\n", "main: a.txt")
	gitC(t, f, "push", "-q", "origin", "main")
}

// baseConflictCLIWant checks that out names the conflicting task, its files and `mill keep`.
func baseConflictCLIWant(t *testing.T, out string) {
	t.Helper()
	const head = "Conflicts with the base branch (no restack planned):"
	if !strings.Contains(out, head) {
		t.Fatalf("output lacks %q:\n%s", head, out)
	}
	want := "g2/a  conflicts with main in a.txt: run `mill keep`"
	if !strings.Contains(out, want) {
		t.Errorf("output lacks %q:\n%s", want, out)
	}
	if strings.Contains(out, "mill task rebase") {
		t.Errorf("output points at `mill task rebase`, which refuses published tasks:\n%s", out)
	}
}

func TestSyncPrintsBaseConflictWithFilesAndKeepCommand(t *testing.T) {
	t.Parallel()
	root, bare := chainPublished(t, true)
	baseConflictCLIMoveBase(t, bare)
	r := run(t, root, nil, "sync")
	if r.code != ExitOK {
		t.Fatalf("sync: %+v", r)
	}
	baseConflictCLIWant(t, r.stdout)
}

func TestSyncPrintsNoBaseConflictSectionWhenNothingConflicts(t *testing.T) {
	t.Parallel()
	root, _ := chainPublished(t, true)
	r := run(t, root, nil, "sync")
	if r.code != ExitOK || strings.Contains(r.stdout, "Conflicts with the base branch") {
		t.Fatalf("sync: %+v", r)
	}
}

func TestKeepPrintsBaseConflictFromSyncResult(t *testing.T) {
	t.Parallel()
	var out strings.Builder
	empty, _ := printKeeperSections(&out, &keeper.Result{Sync: syncer.Result{Conflicting: []syncer.BaseConflict{
		{TaskID: "g2/a", Base: "main", Files: []string{"a.txt"}, Command: "mill keep"},
	}}})
	if empty {
		t.Error("empty = true after printing the conflict section")
	}
	baseConflictCLIWant(t, out.String())

	out.Reset()
	if empty, _ := printKeeperSections(&out, &keeper.Result{}); !empty || out.Len() != 0 {
		t.Errorf("no conflicts printed %q (empty=%v)", out.String(), empty)
	}
}
