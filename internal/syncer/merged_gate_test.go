package syncer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
)

// smergedSetup is the stack p <- c, both published, with p merged into main so that a sync
// restacks c and re-gates it. The gate leaves a marker file. onRestacked runs on the first
// fetch after c was restacked: that is the fetch right before its gate.
func smergedSetup(t *testing.T, onRestacked func(e *smEnv) error) (*smEnv, string) {
	t.Helper()
	e := smSetup(t)
	marker := filepath.Join(t.TempDir(), "gated")
	e.o.Cfg.CheckCmd = "[ -f d.txt ] || touch '" + marker + "'" // only c's gate leaves it
	e.o.MergeRecheckInterval = time.Millisecond
	var tick int
	e.o.Now = func() time.Time { tick++; return time.Unix(int64(tick), 0) }
	e.smPublish(t, "p")
	e.smPublish(t, "c")
	e.smMerge(t, "review/"+e.ids["p"], "main")
	done := false
	e.o.Fetch = func(ctx context.Context, dir, remote string) error {
		evs, err := e.o.Store.TaskEvents(ctx, e.ids["c"])
		if err != nil {
			return err
		}
		restacked := false
		for _, ev := range evs {
			restacked = restacked || ev.Kind == "task-restacked"
		}
		if restacked && !done {
			done = true
			if err := onRestacked(e); err != nil {
				return err
			}
		}
		return gitx.Fetch(ctx, dir, remote)
	}
	return e, marker
}

func TestSyncLandsMergedInsteadOfGateAfterRestack(t *testing.T) {
	t.Parallel()
	e, marker := smergedSetup(t, func(e *smEnv) error {
		e.smMerge(t, "review/"+e.ids["c"], "main")
		return nil
	})
	c := e.ids["c"]

	res, err := Sync(context.Background(), e.o)
	if err != nil {
		t.Fatalf("sync: %v\n%s", err, e.out)
	}
	if !raceLanded(res, c) {
		t.Fatalf("landed = %+v, want %s\n%s", res.Landed, c, e.out)
	}
	if tk, err := e.o.Store.GetTask(context.Background(), c); err != nil || tk.Status != store.TaskLanded {
		t.Fatalf("task = %+v, err %v; want landed", tk, err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Errorf("the gate ran for a merged task\n%s", e.out)
	}
	if raceRepublished(res, c) {
		t.Errorf("republished = %+v, want %s not re-published", res.Republished, c)
	}
	if n := e.smEventKinds(t, c)["task-landed"]; n != 1 {
		t.Errorf("task-landed events = %d, want 1", n)
	}
}

func TestSyncFetchFailureBeforeGateStopsInsteadOfGating(t *testing.T) {
	t.Parallel()
	e, marker := smergedSetup(t, func(e *smEnv) error { return errors.New("remote unreachable") })

	_, err := Sync(context.Background(), e.o)
	if err == nil || !strings.Contains(err.Error(), "fetch origin") || !strings.Contains(err.Error(), "remote unreachable") || !strings.Contains(err.Error(), "mill sync") {
		t.Fatalf("sync error = %v, want the failed fetch of origin and the next step\n%s", err, e.out)
	}
	if _, serr := os.Stat(marker); serr == nil {
		t.Errorf("the gate ran after a failed fetch")
	}
}

// TestSyncLandsMergedInsteadOfGateOnRepublish covers a published task with new work to push
// whose review merged after the sync's fetch: it is landed, not re-gated and re-published.
func TestSyncLandsMergedInsteadOfGateOnRepublish(t *testing.T) {
	t.Parallel()
	e := smSetup(t)
	ctx := context.Background()
	marker := filepath.Join(t.TempDir(), "gated")
	e.o.Cfg.CheckCmd = "touch '" + marker + "'"
	e.o.MergeRecheckInterval = time.Millisecond
	var tick int
	e.o.Now = func() time.Time { tick++; return time.Unix(int64(tick), 0) }
	e.smPublish(t, "p")
	e.smPublish(t, "c")
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	c := e.ids["c"]
	br, err := e.o.Store.GetBranch(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	head := writeCommit(t, br.Worktree, "more.txt", "more work")
	br.HeadSHA, br.GateSHA = head, head
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	fetches := 0
	e.o.Fetch = func(ctx context.Context, dir, remote string) error {
		fetches++
		if fetches == 2 { // the fetch right before the re-publish
			e.smMerge(t, "review/"+c, "main")
		}
		return gitx.Fetch(ctx, dir, remote)
	}

	res, err := Sync(ctx, e.o)
	if err != nil {
		t.Fatalf("sync: %v\n%s", err, e.out)
	}
	if !raceLanded(res, c) {
		t.Fatalf("landed = %+v, want %s (fetches %d)\n%s", res.Landed, c, fetches, e.out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Errorf("the gate ran for a merged task\n%s", e.out)
	}
	if raceRepublished(res, c) {
		t.Errorf("republished = %+v, want %s not re-published", res.Republished, c)
	}
}
