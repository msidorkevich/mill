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

// mergeRecheckEnv is a ciFixEnv with ci_fix on whose status hook runs after the pass's sync:
// it may merge the published task on the bare remote, and it moves the injected clock forward
// by advance. Fetches of the merge re-check are counted.
type mergeRecheckEnv struct {
	*ciFixEnv
	fetches atomic.Int32
	pub     string // the published head of g1/a
}

func mergeRecheckCISetup(t *testing.T, merge bool, advance time.Duration, fetchErr error) *mergeRecheckEnv {
	t.Helper()
	e := &mergeRecheckEnv{ciFixEnv: ciFixSetup(t, "grep -q 'b task' shared.txt", runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"shared.txt": taskSide + "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	}, true)}
	e.ciFixScript(t, "failure", ciFixChecks...)
	e.pub = e.ciFixPublished(t)
	advanced := filepath.Join(t.TempDir(), "advanced")
	pre := "touch '" + advanced + "' && "
	if merge {
		pre += "git --git-dir='" + e.bare + "' update-ref refs/heads/main " + e.pub + " && "
	}
	e.o.Cfg.Status = pre + e.o.Cfg.Status
	start := e.now
	e.o.Now = func() time.Time {
		if _, err := os.Stat(advanced); err == nil {
			return start.Add(advance)
		}
		return start
	}
	e.o.Sleep = func(context.Context, time.Duration) error { return nil }
	e.o.Fetch = func(ctx context.Context, dir, remote string) error {
		e.fetches.Add(1)
		if fetchErr != nil {
			return fetchErr
		}
		return gitx.Fetch(ctx, dir, remote)
	}
	return e
}

func mergeRecheckLanded(res Result, id string) bool {
	for _, l := range res.Sync.Landed {
		if l.TaskID == id {
			return true
		}
	}
	return false
}

func mergeRecheckStatus(t *testing.T, s *store.Store, id string) store.Task {
	t.Helper()
	tk, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func TestMergeRecheckLandsTaskMergedBeforeCIFixer(t *testing.T) {
	t.Parallel()
	e := mergeRecheckCISetup(t, true, 2*time.Minute, nil)

	res := e.pass(t)
	if !mergeRecheckLanded(res, taskID) {
		t.Fatalf("landed = %+v, want %s\n%s", res.Sync.Landed, taskID, e.out)
	}
	if tk := mergeRecheckStatus(t, e.o.Store, taskID); tk.Status != store.TaskLanded {
		t.Fatalf("status = %s (%s), want landed", tk.Status, tk.Reason)
	}
	if n := len(e.fake.Calls()); n != 0 || len(res.Fixed) != 0 || len(res.Republished) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("agent calls = %d, result = %+v; want no fixer and no re-publish", n, res)
	}
	if ref := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID)); ref != e.pub {
		t.Fatalf("review branch = %s, want %s unchanged", ref, e.pub)
	}
	if n := e.fetches.Load(); n != 1 {
		t.Fatalf("re-check fetches = %d, want 1", n)
	}
}

func TestMergeRecheckFetchesAtMostOncePerMinute(t *testing.T) {
	t.Parallel()
	e := mergeRecheckCISetup(t, false, 59*time.Second, nil)

	res := e.pass(t)
	if n := e.fetches.Load(); n != 0 {
		t.Fatalf("re-check fetches = %d, want none within a minute of the sync's fetch", n)
	}
	if !mergeRecheckStatus(t, e.o.Store, taskID).SentBack || mergeRecheckLanded(res, taskID) {
		t.Fatalf("result = %+v, want the unmerged task sent back\n%s", res, e.out)
	}
}

func TestMergeRecheckFetchFailureStopsTheFixer(t *testing.T) {
	t.Parallel()
	e := mergeRecheckCISetup(t, false, 2*time.Minute, errors.New("remote unreachable"))

	_, err := Pass(context.Background(), e.o)
	if err == nil || !strings.Contains(err.Error(), "fetch origin") || !strings.Contains(err.Error(), "remote unreachable") {
		t.Fatalf("Pass error = %v, want the failed fetch of origin\n%s", err, e.out)
	}
	if n := len(e.fake.Calls()); n != 0 {
		t.Fatalf("agent calls = %d, want no fixer after a failed fetch", n)
	}
	if tk := mergeRecheckStatus(t, e.o.Store, taskID); tk.Status != store.TaskCIRed {
		t.Fatalf("status = %s (%s), want ci-red", tk.Status, tk.Reason)
	}
}

// A published task that conflicts with main is merged on the remote after the sync: neither
// the resolver nor rerere restacks it and nothing is re-published.
func TestMergeRecheckLandsTaskMergedBeforeResolverOrRepublish(t *testing.T) {
	t.Parallel()
	for _, rerere := range []bool{false, true} {
		e := setup(t, "true", runner.Script{
			runner.RoleResolver: {resolverStep(map[string]string{"shared.txt": resolved})},
			runner.RoleVerifier: {verdictStep("pass")},
		})
		ctx := context.Background()
		if _, err := publish.Publish(ctx, publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID}); err != nil {
			t.Fatal(err)
		}
		br, err := e.o.Store.GetBranch(ctx, taskID)
		if err != nil {
			t.Fatal(err)
		}
		tip := e.moveMain(t, "shared.txt", mainSide)
		if rerere {
			e.recordResolution(t, tip)
		}
		// The merge of the review, kept off main on the remote until the re-check's fetch.
		merge := git(t, e.root, "commit-tree", tip+"^{tree}", "-p", tip, "-p", br.PublishedSHA, "-m", "merge review")
		git(t, e.root, "push", "-q", "origin", merge+":refs/merge-recheck/merge")
		var fetches atomic.Int32
		e.o.MergeRecheckInterval = -1
		e.o.Fetch = func(ctx context.Context, dir, remote string) error {
			if fetches.Add(1) == 1 {
				git(t, e.bare, "update-ref", "refs/heads/main", merge)
			}
			return gitx.Fetch(ctx, dir, remote)
		}

		res := e.pass(t)
		if !mergeRecheckLanded(res, taskID) || fetches.Load() == 0 {
			t.Fatalf("rerere %v: landed = %+v, fetches %d; want %s landed\n%s", rerere, res.Sync.Landed, fetches.Load(), taskID, e.out)
		}
		if n := e.roleCalls(runner.RoleResolver); n != 0 || len(res.Rebased) != 0 || len(res.Republished) != 0 || len(res.Sync.Republished) != 0 {
			t.Fatalf("rerere %v: resolver runs %d, result = %+v; want no restack and no re-publish", rerere, n, res)
		}
		if ref := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID)); ref != br.PublishedSHA {
			t.Fatalf("rerere %v: review branch = %s, want %s unchanged", rerere, ref, br.PublishedSHA)
		}
		if head := git(t, e.wt, "rev-parse", "HEAD"); head != e.head {
			t.Fatalf("rerere %v: worktree head = %s, want %s", rerere, head, e.head)
		}
		if tk := mergeRecheckStatus(t, e.o.Store, taskID); tk.Status != store.TaskLanded {
			t.Fatalf("rerere %v: status = %s (%s), want landed", rerere, tk.Status, tk.Reason)
		}
		// The restack was decided by the pass and dropped by its re-check, which the result
		// lists as a skip.
		skipped := false
		for _, sk := range res.Skipped {
			skipped = skipped || (sk.TaskID == taskID && strings.Contains(sk.Reason, "since the snapshot"))
		}
		if !skipped {
			t.Fatalf("rerere %v: skipped = %+v, want %s skipped by the pass's re-check", rerere, res.Skipped, taskID)
		}
	}
}

// A fan-in task whose re-merge conflicts is merged on the remote after the sync: neither the
// resolver nor a re-publish runs for it.
func TestMergeRecheckLandsFanInTaskMergedBeforeRestack(t *testing.T) {
	t.Parallel()
	f := remergeConflict(t, runner.Script{
		runner.RoleResolver: {resolverStep(map[string]string{"fan.txt": "one\ntwo\nthree\nfour\nfive a b\n"})},
		runner.RoleVerifier: {verdictStep("pass")},
	})
	// The fan-in's head, kept off main on the remote until the re-check's fetch.
	git(t, f.root, "push", "-q", "origin", f.cHead+":refs/merge-recheck/c")
	var fetches atomic.Int32
	f.o.MergeRecheckInterval = -1
	f.o.Fetch = func(ctx context.Context, dir, remote string) error {
		if fetches.Add(1) == 1 {
			git(t, f.bare, "update-ref", "refs/heads/main", f.cHead)
		}
		return gitx.Fetch(ctx, dir, remote)
	}

	res := f.pass(t)
	if !mergeRecheckLanded(res, fanInID) || fetches.Load() == 0 {
		t.Fatalf("landed = %+v, fetches %d; want %s landed\n%s", res.Sync.Landed, fetches.Load(), fanInID, f.out)
	}
	if n := f.roleCalls(runner.RoleResolver); n != 0 || f.gates(t) != 0 || len(res.Rebased) != 0 || len(res.Republished) != 0 {
		t.Fatalf("resolver runs %d, gates %d, result = %+v; want no restack and no re-publish", n, f.gates(t), res)
	}
	if head := git(t, f.cWT, "rev-parse", "HEAD"); head != f.cHead {
		t.Fatalf("fan-in head = %s, want %s unchanged", head, f.cHead)
	}
	if tk := mergeRecheckStatus(t, f.o.Store, fanInID); tk.Status != store.TaskLanded {
		t.Fatalf("status = %s (%s), want landed", tk.Status, tk.Reason)
	}
}

// The sync restacks child g1/c onto its parent's new head and the child's gate is red; the
// gate pushes the restacked head to main on the remote, so the child merged after the sync's
// merge detection. Keep lands it instead of running the fixer and re-publishing it.
func TestMergeRecheckLandsTaskMergedBeforeGateRedFixer(t *testing.T) {
	t.Parallel()
	e := ksmSetup(t)
	e.fake = runner.NewFake(runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"c.txt": "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	})
	e.o.Pipeline.Runner = e.fake
	pushed := filepath.Join(t.TempDir(), "pushed")
	check := "if [ ! -e '" + pushed + "' ]; then touch '" + pushed + "' && git push -q '" + e.bare +
		"' HEAD:refs/heads/main; fi; grep -q fixed c.txt"
	e.o.Cfg.CheckCmd, e.o.Pipeline.Cfg.CheckCmd = check, check
	e.o.MergeRecheckInterval = -1
	parent := writeCommit(t, e.wt, "a2.txt", "more work on a\n", "more work on a")
	ctx := context.Background()
	br, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	br.HeadSHA, br.GateSHA = parent, parent
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}

	res := e.pass(t)
	if len(res.Sync.GateRed) != 1 || res.Sync.GateRed[0].TaskID != ksmChild {
		t.Fatalf("sync gate red = %+v, want %s\n%s", res.Sync.GateRed, ksmChild, e.out)
	}
	if !mergeRecheckLanded(res, ksmChild) {
		t.Fatalf("landed = %+v, want %s\n%s", res.Sync.Landed, ksmChild, e.out)
	}
	if n := e.roleCalls(runner.RoleImplementer); n != 0 || len(res.Fixed) != 0 || len(res.Republished) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("fixer runs %d, result = %+v; want no fixer and no re-publish", n, res)
	}
	if tk := mergeRecheckStatus(t, e.o.Store, ksmChild); tk.Status != store.TaskLanded {
		t.Fatalf("status = %s (%s), want landed", tk.Status, tk.Reason)
	}
}
