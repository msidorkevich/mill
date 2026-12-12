package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func TestSyncLandsGoalTaskSetBackToFailedOnceItsPublishedCommitMerged(t *testing.T) {
	t.Parallel()
	root, bare := chainPublished(t, true)
	ctx := context.Background()
	s := openTestStore(t, root)
	// A retry of the published task ran and failed; its published commit stays recorded.
	for _, st := range []string{store.TaskPending, store.TaskRunning, store.TaskFailed} {
		if err := s.SetTaskStatus(ctx, "g2/a", st, "", "retry"); err != nil {
			t.Fatal(err)
		}
	}

	f := forge(t, bare)
	gitC(t, f, "fetch", "-q", "origin")
	gitC(t, f, "merge", "-q", "--no-ff", "-m", "Merge review/g2/a", "origin/review/g2/a")
	merge := gitC(t, f, "rev-parse", "HEAD")
	gitC(t, f, "push", "-q", "origin", "main")

	r := run(t, root, nil, "sync")
	if r.code != ExitOK {
		t.Fatalf("sync: %+v", r)
	}
	if !strings.Contains(r.stdout, "g2/a: landed in "+merge[:8]) {
		t.Errorf("output does not report g2/a landed:\n%s", r.stdout)
	}
	if tk, _ := s.GetTask(ctx, "g2/a"); tk.Status != store.TaskLanded {
		t.Errorf("g2/a status = %s, want landed", tk.Status)
	}
	if ev := lastEvent(t, s, "g2/a", "task-landed"); ev["commit"] != merge {
		t.Errorf("task-landed = %v", ev)
	}
}
