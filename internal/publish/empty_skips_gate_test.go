package publish

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// staleGateFixture is fixture with a gate recorded at another commit than the head and a
// check_cmd that writes a marker file and fails. When empty is set, the task's own change is
// already on its base (its last commit undoes x.txt), so it has no net change. It returns the
// options and the marker's path.
func staleGateFixture(t *testing.T, empty bool) (Options, string) {
	t.Helper()
	ctx := context.Background()
	o, _, br := fixture(t)
	if empty {
		git(t, br.Worktree, "rm", "-q", "x.txt")
		git(t, br.Worktree, "commit", "-q", "-m", "undo x")
		br.HeadSHA = git(t, br.Worktree, "rev-parse", "HEAD")
	}
	br.GateSHA = "0000000000000000000000000000000000000000"
	if err := o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "gate-ran")
	o.Cfg.CheckCmd = "echo ran > '" + marker + "'; exit 1"
	return o, marker
}

func TestEmptyNetChangeLandsWithoutGate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, marker := staleGateFixture(t, true)

	res, err := Publish(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Empty {
		t.Errorf("result = %+v, want an empty landing", res)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("check_cmd ran (marker stat: %v)", err)
	}
	if tk, _ := o.Store.GetTask(ctx, "t1"); tk.Status != store.TaskLanded {
		t.Errorf("task status = %s, want landed", tk.Status)
	}
	landed := emptyPubLanded(t, o.Store, "t1")
	if len(landed) != 1 || landed[0]["method"] != MethodEmpty {
		t.Errorf("task-landed events = %v, want one with method empty", landed)
	}
}

func TestRealChangeIsStillGated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, marker := staleGateFixture(t, false)

	_, err := Publish(ctx, o)
	if err == nil || !strings.Contains(err.Error(), "gate") {
		t.Fatalf("Publish error = %v, want a refusal by the gate", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("check_cmd did not run: %v", err)
	}
	if tk, _ := o.Store.GetTask(ctx, "t1"); tk.Status == store.TaskLanded || tk.Status == store.TaskPublished {
		t.Errorf("task status = %s, want it not published", tk.Status)
	}
}
