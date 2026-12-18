package cli

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestKeepWatchLandedGoalExitsAfterLandingPass(t *testing.T) {
	t.Parallel()
	root, bare := rwRepo(t, "")
	if r := rwRun(t, context.Background(), root, nil, "run", "g2", "--no-watch"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	hung := runwHung(t) // only a hung watch gets this far
	waits := 0
	wait := func(ctx context.Context, d time.Duration) bool {
		waits++
		if waits == 1 {
			mergeReview(t, forge(t, bare), "g2/a")
		}
		if hung() {
			t.Error("keep kept watching after the review branch was merged")
			return false
		}
		return rwSleep(ctx)
	}
	r := rwRun(t, context.Background(), root, wait, "keep", "g2", "--watch", "--interval", "10s")
	if r.code != ExitOK {
		t.Fatalf("keep: %+v", r)
	}
	if !strings.Contains(r.stdout, "Landed: g2") {
		t.Errorf("output lacks the landed line:\n%s", r.stdout)
	}
	if waits != 1 {
		t.Errorf("keep waits = %d, want 1 (the pass after the merge lands the goal)", waits)
	}
}

func TestKeepWatchLandedWithoutGoalKeepsLooping(t *testing.T) {
	t.Parallel()
	root, bare := rwRepo(t, "")
	if r := rwRun(t, context.Background(), root, nil, "run", "g2", "--no-watch"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waits := 0
	wait := func(ctx context.Context, d time.Duration) bool {
		waits++
		if waits == 1 {
			mergeReview(t, forge(t, bare), "g2/a")
		}
		if waits == 3 {
			cancel()
		}
		return rwSleep(ctx)
	}
	r := rwRun(t, ctx, root, wait, "keep", "--watch", "--interval", "10s")
	if r.code != ExitOK {
		t.Fatalf("keep: %+v", r)
	}
	if waits != 3 {
		t.Errorf("keep waits = %d, want 3 (looping until cancelled)", waits)
	}
	if strings.Contains(r.stdout, "Landed: g2") {
		t.Errorf("keep without a goal printed the landed line:\n%s", r.stdout)
	}
}
