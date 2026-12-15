package keeper

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// kmergedSetup is a published task whose restack onto a moved main conflicts, so that the
// pass gates and re-publishes it. Its gate check leaves a marker file. fetch is called with the
// number of each re-check fetch before it runs; the review merge is kept off main until then.
func kmergedSetup(t *testing.T, fetch func(n int32, bare, merge string) error) (*env, string, string, *atomic.Int32) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "gated")
	e := setup(t, "touch '"+marker+"'", runner.Script{
		runner.RoleResolver: {resolverStep(map[string]string{"shared.txt": resolved})},
		runner.RoleVerifier: {verdictStep("pass")},
	})
	ctx := context.Background()
	if _, err := publish.Publish(ctx, publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	br, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	tip := e.moveMain(t, "shared.txt", mainSide)
	merge := git(t, e.root, "commit-tree", tip+"^{tree}", "-p", tip, "-p", br.PublishedSHA, "-m", "merge review")
	git(t, e.root, "push", "-q", "origin", merge+":refs/kmerged/merge")
	var fetches atomic.Int32
	e.o.MergeRecheckInterval = -1
	e.o.Fetch = func(ctx context.Context, dir, remote string) error {
		if err := fetch(fetches.Add(1), e.bare, merge); err != nil {
			return err
		}
		return gitx.Fetch(ctx, dir, remote)
	}
	return e, marker, br.PublishedSHA, &fetches
}

func TestPassLandsMergedTaskInsteadOfGating(t *testing.T) {
	t.Parallel()
	e, marker, _, fetches := kmergedSetup(t, func(n int32, bare, merge string) error {
		if n >= 2 { // the fetch just before the gate
			git(t, bare, "update-ref", "refs/heads/main", merge)
		}
		return nil
	})
	hook := filepath.Join(t.TempDir(), "hook")
	e.o.Cfg.OnUpdate = "touch '" + hook + "'"

	res, err := Pass(context.Background(), e.o)
	if err != nil {
		t.Fatalf("Pass: %v\n%s", err, e.out)
	}
	if !mergeRecheckLanded(res, taskID) {
		t.Fatalf("landed = %+v, want %s (fetches %d)\n%s\n%+v", res.Sync.Landed, taskID, fetches.Load(), e.out, res)
	}
	if tk := mergeRecheckStatus(t, e.o.Store, taskID); tk.Status != store.TaskLanded {
		t.Fatalf("status = %s (%s), want landed", tk.Status, tk.Reason)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Errorf("the gate ran for a merged task\n%s", e.out)
	}
	if _, err := os.Stat(hook); err == nil {
		t.Errorf("the update hook ran for a merged task")
	}
	if n := e.keeperGates(t); n != 0 || len(res.Republished) != 0 || len(res.Sync.Republished) != 0 {
		t.Errorf("gates %d, result %+v; want no gate and no re-publish", n, res)
	}
}

func TestPassFetchFailureBeforeGateStopsInsteadOfGating(t *testing.T) {
	t.Parallel()
	e, marker, _, _ := kmergedSetup(t, func(n int32, bare, merge string) error {
		if n >= 2 {
			return errors.New("remote unreachable")
		}
		return nil
	})
	e.o.Sleep = func(context.Context, time.Duration) error { return nil }

	_, err := Pass(context.Background(), e.o)
	if err == nil || !strings.Contains(err.Error(), "fetch origin") || !strings.Contains(err.Error(), "remote unreachable") {
		t.Fatalf("Pass error = %v, want the failed fetch of origin\n%s", err, e.out)
	}
	if !strings.Contains(err.Error(), "the next pass retries") {
		t.Errorf("error %q does not say what to do next", err)
	}
	if _, serr := os.Stat(marker); serr == nil {
		t.Errorf("the gate ran after a failed fetch")
	}
}
