package cli

import (
	"context"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

func TestRunRecordsWatchFromStart(t *testing.T) {
	t.Parallel()
	root, bare := rwRepo(t, "")
	var during []store.KeeperWatch
	hung := runwHung(t) // only a hung watch gets this far
	waits := 0
	wait := func(ctx context.Context, d time.Duration) bool {
		waits++
		if waits == 1 {
			ws, err := openTestStore(t, root).KeeperWatches(context.Background())
			if err != nil {
				t.Error(err)
			}
			during = ws
			mergeReview(t, forge(t, bare), "g2/a")
		}
		if hung() {
			t.Error("the run kept watching after the review branch was merged")
			return false
		}
		return rwSleep(ctx)
	}
	if r := rwRun(t, context.Background(), root, wait, "run", "g2"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	// While the run watches, its one record (made at its start) covers goal g2 and is live.
	if len(during) != 1 {
		t.Fatalf("keeper watches while mill run watched = %+v, want exactly one", during)
	}
	w := during[0]
	if w.Command != "run" || w.GoalID != "g2" || w.RepoRoot != root || !w.StoppedAt.IsZero() {
		t.Errorf("watch = %+v, want an unstopped mill run record of g2 in %s", w, root)
	}
	after, err := openTestStore(t, root).KeeperWatches(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 1 || after[0].ID != w.ID {
		t.Fatalf("keeper watches after the run = %+v, want only record %d", after, w.ID)
	}
	if after[0].Live || after[0].StopReason != watchLanded {
		t.Errorf("record after the run = %+v, want stopped as %q", after[0], watchLanded)
	}
}

func TestRunWithoutWatchLeavesNoWatchRecord(t *testing.T) {
	t.Parallel()
	root, _ := rwRepo(t, "")
	if r := rwRun(t, context.Background(), root, nil, "run", "g2", "--no-watch"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	ws, err := openTestStore(t, root).KeeperWatches(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 0 {
		t.Errorf("keeper watches = %+v, want none after a run that never watched", ws)
	}
}
