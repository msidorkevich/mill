package keeper

import (
	"context"
	"slices"
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/syncer"
)

// kpsEach runs fn in a parallel subtest for each published status that a CI result gives.
func kpsEach(t *testing.T, fn func(t *testing.T, status string)) {
	t.Helper()
	for _, status := range []string{store.TaskCIGreen, store.TaskCIRed} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			fn(t, status)
		})
	}
}

// kpsPublish publishes g1/a, puts it in status and returns its published head.
func kpsPublish(t *testing.T, e *env, status string) string {
	t.Helper()
	if _, err := publish.Publish(context.Background(), publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, e.o.Store, taskID, status)
	return kpsBranch(t, e).PublishedSHA
}

func kpsBranch(t *testing.T, e *env) store.Branch {
	t.Helper()
	br, err := e.o.Store.GetBranch(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	return br
}

func kpsTask(t *testing.T, e *env) store.Task {
	t.Helper()
	tk, err := e.o.Store.GetTask(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

// kpsMoveBranch rebases g1/a's branch onto tip and records its new head and base; gated says
// whether its gate passed there. The review branch keeps the old head.
func kpsMoveBranch(t *testing.T, e *env, tip string, gated bool) store.Branch {
	t.Helper()
	git(t, e.wt, "rebase", "-q", tip)
	br := kpsBranch(t, e)
	br.HeadSHA, br.BaseSHA, br.StartSHA = git(t, e.wt, "rev-parse", "HEAD"), tip, tip
	if gated {
		br.GateSHA = br.HeadSHA
	}
	if err := e.o.Store.SaveBranch(context.Background(), br); err != nil {
		t.Fatal(err)
	}
	return br
}

// kpsAssertRepublished checks that g1/a is published, gated at a new head and pushed once, on
// top of tip.
func kpsAssertRepublished(t *testing.T, e *env, res Result, old, tip string) {
	t.Helper()
	if n := len(res.Republished) + len(res.Sync.Republished); n != 1 || len(res.Blocked)+len(res.Sync.Blocked) != 0 {
		t.Fatalf("republished %d times, result = %+v; want once\n%s", n, res, e.out)
	}
	if tk := kpsTask(t, e); tk.Status != store.TaskPublished || tk.Reason != "" || tk.RestackBlockedFrom != "" {
		t.Fatalf("task = %s %q from %q, want published\n%s", tk.Status, tk.Reason, tk.RestackBlockedFrom, e.out)
	}
	br := kpsBranch(t, e)
	head := git(t, e.wt, "rev-parse", "HEAD")
	if head == e.head || br.HeadSHA != head || br.GateSHA != head {
		t.Fatalf("branch = %+v, worktree head %s; want gated at a new head", br, head)
	}
	remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID))
	if remote == old || remote != br.PublishedSHA {
		t.Fatalf("review branch = %s, old %s, recorded %s", remote, old, br.PublishedSHA)
	}
	if parent := git(t, e.bare, "rev-parse", remote+"^"); parent != tip {
		t.Fatalf("published commit is on %s, want main's tip %s", parent, tip)
	}
}

func TestPublishedStatusTaskIsRestackedGatedAndRepublished(t *testing.T) {
	t.Parallel()
	kpsEach(t, func(t *testing.T, status string) {
		e := setup(t, "true", runner.Script{})
		old := kpsPublish(t, e, status)
		tip := e.moveMain(t, "shared.txt", mainSide)
		e.recordResolution(t, tip)

		res := e.pass(t)
		if len(res.Rebased) != 1 || e.keeperGates(t) != 1 {
			t.Fatalf("rebased = %+v, keeper gates = %d; want one each\n%s", res.Rebased, e.keeperGates(t), e.out)
		}
		kpsAssertRepublished(t, e, res, old, tip)
	})
}

func TestPublishedStatusTaskRedAfterRestackIsFixedAndRepublished(t *testing.T) {
	t.Parallel()
	kpsEach(t, func(t *testing.T, status string) {
		e := setup(t, "test -f fixed.txt || ! test -f broken.txt", runner.Script{
			runner.RoleImplementer: {implStep(map[string]string{"fixed.txt": "fixed\n"})},
			runner.RoleVerifier:    {verdictStep("pass")},
		})
		old := kpsPublish(t, e, status)
		e.moveMain(t, "broken.txt", "broken\n")
		tip := e.moveMain(t, "shared.txt", mainSide)
		e.recordResolution(t, tip)

		res := e.pass(t)
		if !slices.Equal(res.Fixed, []string{taskID}) {
			t.Fatalf("fixed = %v, want %s\n%s", res.Fixed, taskID, e.out)
		}
		kpsAssertRepublished(t, e, res, old, tip)
	})
}

// The sync restacks the published child g1/c onto its parent's new head and its gate is red:
// the keeper runs the fixer on it and re-publishes it.
func TestPublishedStatusTaskWithRedSyncGateIsFixedAndRepublished(t *testing.T) {
	t.Parallel()
	kpsEach(t, func(t *testing.T, status string) {
		e := ksmSetup(t)
		e.fake = runner.NewFake(runner.Script{
			runner.RoleImplementer: {implStep(map[string]string{"c.txt": "fixed\n"})},
			runner.RoleVerifier:    {verdictStep("pass")},
		})
		e.o.Pipeline.Runner = e.fake
		e.ksmPublish(t, taskID)
		e.ksmPublish(t, ksmChild)
		storetest.SetStatus(t, e.o.Store, ksmChild, status)
		check := "test ! -e c.txt || grep -q fixed c.txt"
		e.o.Cfg.CheckCmd, e.o.Pipeline.Cfg.CheckCmd = check, check
		ctx := context.Background()
		br := kpsBranch(t, e.env)
		br.HeadSHA = writeCommit(t, e.wt, "a2.txt", "more work on a\n", "more work on a")
		br.GateSHA = br.HeadSHA
		if err := e.o.Store.SaveBranch(ctx, br); err != nil {
			t.Fatal(err)
		}
		e.ksmPublish(t, taskID)

		res := e.pass(t)
		if len(res.Sync.GateRed) != 1 || res.Sync.GateRed[0].TaskID != ksmChild || !slices.Equal(res.Fixed, []string{ksmChild}) {
			t.Fatalf("red gates = %+v, fixed = %v; want %s\n%s", res.Sync.GateRed, res.Fixed, ksmChild, e.out)
		}
		child, err := e.o.Store.GetBranch(ctx, ksmChild)
		if err != nil {
			t.Fatal(err)
		}
		tk, err := e.o.Store.GetTask(ctx, ksmChild)
		if err != nil {
			t.Fatal(err)
		}
		if tk.Status != store.TaskPublished || child.GateSHA != child.HeadSHA {
			t.Fatalf("task = %s %q, branch = %+v; want published and gated\n%s", tk.Status, tk.Reason, child, e.out)
		}
		ref := "refs/heads/" + publish.ReviewRef(ksmChild)
		if remote := git(t, e.bare, "rev-parse", ref); remote != child.PublishedSHA || git(t, e.bare, "show", ref+":c.txt") != "fixed" {
			t.Fatalf("review branch = %s, recorded %s; want the fixed code\n%s", remote, child.PublishedSHA, e.out)
		}
	})
}

func TestPublishedStatusTaskGateIsDeferredToCI(t *testing.T) {
	t.Parallel()
	kpsEach(t, func(t *testing.T, status string) {
		e := ciGateSetup(t, "true", runner.Script{}, "ci", false)
		storetest.SetStatus(t, e.o.Store, taskID, status)
		old := e.ciFixPublished(t)
		e.ciGateRestackByRerere(t)

		res := e.pass(t)
		head := git(t, e.wt, "rev-parse", "HEAD")
		if d := e.ciGateDeferred(t); !slices.Equal(d, []string{head}) || e.ciGateRuns(t) != 0 {
			t.Fatalf("gate-deferred-to-ci events name %v, gate runs = %d; want [%s] and none\n%s", d, e.ciGateRuns(t), head, e.out)
		}
		if tk := kpsTask(t, e.env); len(res.Republished) != 1 || e.ciFixPublished(t) == old || tk.Status != store.TaskPublished {
			t.Fatalf("task = %s, result = %+v; want re-published\n%s", tk.Status, res, e.out)
		}
	})
}

func TestRestackBlockedPublishedStatusTaskIsRestoredAndRepublished(t *testing.T) {
	t.Parallel()
	kpsEach(t, func(t *testing.T, status string) {
		e := setup(t, "true", runner.Script{
			runner.RoleResolver: {resolverStep(nil)}, // leaves the conflict markers
		})
		old := kpsPublish(t, e, status)
		e.moveMain(t, "shared.txt", mainSide)
		if res := e.pass(t); len(res.Blocked) != 1 {
			t.Fatalf("result = %+v, want blocked by the conflict\n%s", res, e.out)
		}
		if tk := kpsTask(t, e); tk.Status != store.TaskBlocked || tk.RestackBlockedFrom != status {
			t.Fatalf("task = %s from %q, want blocked from %s", tk.Status, tk.RestackBlockedFrom, status)
		}

		// main takes its change back: the restack replays cleanly.
		tip := e.moveMain(t, "shared.txt", original)
		res := e.pass(t)
		if !slices.Equal(res.Sync.Restored, []syncer.Restored{{TaskID: taskID, Status: status}}) {
			t.Fatalf("restored = %+v, want %s\n%s", res.Sync.Restored, status, e.out)
		}
		kpsAssertRepublished(t, e, res, old, tip)
	})
}

// A blocked task whose branch already contains the base has nothing to restack: it is
// restored, gated and re-published.
func TestUnblockedPublishedStatusTaskIsRepublished(t *testing.T) {
	t.Parallel()
	kpsEach(t, func(t *testing.T, status string) {
		e := setup(t, "true", runner.Script{})
		ctx := context.Background()
		old := kpsPublish(t, e, status)
		tip := e.moveMain(t, "other.txt", "other\n")
		git(t, e.root, "fetch", "-q", "origin")
		br := kpsMoveBranch(t, e, tip, false)
		if err := e.o.Store.BlockRestack(ctx, taskID, status, "keeper: rebasing failed"); err != nil {
			t.Fatal(err)
		}

		e.o.Claimer = store.NewClaimer("keep")
		k := &keeper{Options: e.o, upstream: "origin/main", res: &Result{}, recheck: &mergeRecheck{}}
		if err := k.claims().WithClaim(ctx, taskID, store.TaskBlocked, func() error {
			return k.rebase(ctx, kpsTask(t, e), br, "origin/main", tip, false)
		}); err != nil {
			t.Fatal(err)
		}
		kpsAssertRepublished(t, e, *k.res, old, tip)
	})
}

func TestHookRetryRunsFailedPublishHookOfPublishedStatusTask(t *testing.T) {
	t.Parallel()
	kpsEach(t, func(t *testing.T, status string) {
		e := hookRetrySetup(t, 1)
		storetest.SetStatus(t, e.o.Store, taskID, status)

		res := e.pass(t)
		if !slices.Equal(res.HookRetries, []HookRetry{{TaskID: taskID, OK: true, PRURL: "https://example.test/pr/7"}}) {
			t.Fatalf("retries = %+v, want one successful retry\n%s", res.HookRetries, e.out)
		}
		if n := hookOrderRuns(t, e); n != 2 {
			t.Errorf("%d hook runs, want 2 (publish and one retry)", n)
		}
	})
}

func TestCombinedIncludesPublishedStatusTasksAndClearsTheirPairReason(t *testing.T) {
	t.Parallel()
	// a and b are red together; b's later commit removes b.txt, after which they are green.
	e := combinedSetup(t, "! { test -f a.txt && test -f b.txt; }", []string{"a", "b"}, nil)
	ctx := context.Background()
	want := map[string]string{e.ids[0]: store.TaskCIGreen, e.ids[1]: store.TaskCIRed}
	for id, status := range want {
		storetest.SetStatus(t, e.o.Store, id, status)
	}
	res, err := Combined(ctx, e.o)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ran || res.Passed || res.Partner == "" || !slices.Equal(res.Branches, e.ids) {
		t.Fatalf("first check = %+v, want a red pair of %v\n%s", res, e.ids, e.out)
	}

	br, err := e.o.Store.GetBranch(ctx, e.ids[1])
	if err != nil {
		t.Fatal(err)
	}
	git(t, br.Worktree, "rm", "-q", "b.txt")
	git(t, br.Worktree, "commit", "-q", "-m", "drop b.txt")
	br.HeadSHA = git(t, br.Worktree, "rev-parse", "HEAD")
	br.GateSHA = br.HeadSHA
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	if res, err = Combined(ctx, e.o); err != nil || !res.Passed || !slices.Equal(res.Branches, e.ids) {
		t.Fatalf("second check = %+v, %v; want green\n%s", res, err, e.out)
	}
	for id, status := range want {
		tk, err := e.o.Store.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if tk.Status != status || tk.Reason != "" {
			t.Errorf("%s = %s %q, want %s with no reason", id, tk.Status, tk.Reason, status)
		}
	}
}

func TestCIFixActsOnCIRedTask(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "grep -q 'b task' shared.txt", runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"shared.txt": taskSide + "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	}, true)
	storetest.SetStatus(t, e.o.Store, taskID, store.TaskCIRed)
	e.ciFixScript(t, "failure", ciFixChecks...)
	old := e.ciFixPublished(t)

	res := e.pass(t)
	if !slices.Equal(res.Fixed, []string{taskID}) || len(e.ciFixImplPrompts()) != 1 {
		t.Fatalf("result = %+v, want one fixer run\n%s", res, e.out)
	}
	kpsAssertRepublished(t, e.env, res, old, e.base)
}

// The branch already holds the base; only the review lags behind, so the stale-base restack
// moves nothing and fixCI re-publishes the task itself.
func TestCIFailureOfCIRedTaskWithLaggingReviewIsRepublished(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	ctx := context.Background()
	old := e.ciFixPublished(t)
	storetest.SetStatus(t, e.o.Store, taskID, store.TaskCIRed)
	tip := e.moveMain(t, "other.txt", "other\n")
	git(t, e.root, "fetch", "-q", "origin")
	kpsMoveBranch(t, e.env, tip, true)

	e.o.Claimer = store.NewClaimer("keep")
	k := &keeper{Options: e.o, upstream: "origin/main", res: &Result{}, recheck: &mergeRecheck{}}
	if err := k.claims().WithClaim(ctx, taskID, store.TaskCIRed, func() error {
		moved, err := k.ciStaleBase(ctx, taskID, cistatus.Record{Seq: 1, SHA: old, State: "failure"}, false)
		if err == nil && !moved {
			t.Error("the stale base was not acted on")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	kpsAssertRepublished(t, e.env, *k.res, old, tip)
}
