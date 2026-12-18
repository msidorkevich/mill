package keeper

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// queuedCIFixClaim takes the one queued ci-fix item of g1/a for a new claimer, as a worker
// would, and returns it with the claimer.
func queuedCIFixClaim(t *testing.T, s *store.Store) (store.KeeperWork, store.Claimer) {
	t.Helper()
	ctx := context.Background()
	q, err := s.KeeperWorkQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 1 || q[0].Kind != store.KeeperWorkCIFix || q[0].TaskID != taskID || q[0].State != store.KeeperWorkQueued {
		t.Fatalf("keeper work queue = %+v; want one queued ci-fix item for %s", q, taskID)
	}
	c := store.NewClaimer("keep")
	w, ok, err := s.ClaimKeeperWork(ctx, c, q[0].QueuedAt)
	if err != nil || !ok || w.ID != q[0].ID {
		t.Fatalf("claim keeper work = %+v, %v, %v; want item %d", w, ok, err, q[0].ID)
	}
	return w, c
}

// queuedCIFixRun runs the claimed item w with claimer c.
func queuedCIFixRun(t *testing.T, o Options, w store.KeeperWork, c store.Claimer) WorkOutcome {
	t.Helper()
	o.Claimer = c
	out, err := RunWork(context.Background(), o, w)
	if err != nil {
		t.Fatalf("RunWork: %v", err)
	}
	return out
}

// queuedCIFixPass runs a pass with QueueWork that must queue the CI fixer of g1/a without
// running it, and returns its result.
func queuedCIFixPass(t *testing.T, e *env) Result {
	t.Helper()
	e.o.QueueWork = true
	defer func() { e.o.QueueWork = false }()
	res := e.pass(t)
	if len(res.Queued) != 1 || res.Queued[0].TaskID != taskID || !res.Queued[0].Queued || res.Queued[0].Kind != store.KeeperWorkCIFix {
		t.Fatalf("queued = %+v; want the CI fixer of %s\n%s", res.Queued, taskID, e.out)
	}
	if !strings.Contains(e.out.String(), "queued CI fixer for "+taskID+"\n") {
		t.Fatalf("output does not report the queued CI fixer:\n%s", e.out)
	}
	if n := len(e.fake.Calls()); n != 0 || len(res.Fixed) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("agent calls = %d, result = %+v; want no fixer in the pass\n%s", n, res, e.out)
	}
	return res
}

func TestQueuedCIFixPassQueuesRedCIWithoutSendingBack(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	e.ciFixScript(t, "failure", ciFixChecks...)
	pub := e.ciFixPublished(t)

	res := queuedCIFixPass(t, e.env)
	if res.Queued[0].Reason != "CI failed at "+pub {
		t.Fatalf("reason = %q, want the failing published head %s", res.Queued[0].Reason, pub)
	}
	if tk := ciFixStatus(t, e); tk.Status != store.TaskCIRed || tk.SentBack {
		t.Fatalf("task = %s sent back %v; want ci-red, not sent back", tk.Status, tk.SentBack)
	}
	if evs := fixNothingEvents(t, e, CIFixStartedEvent); len(evs) != 0 {
		t.Fatalf("ci-fix-started events = %v; want none before the work runs", evs)
	}

	// The next pass finds the item queued and adds none.
	e.now = e.now.Add(ciFixInterval)
	e.o.QueueWork = true
	res = e.pass(t)
	if len(res.Queued) != 1 || res.Queued[0].Queued {
		t.Fatalf("queued = %+v; want the item already queued", res.Queued)
	}
	queuedCIFixClaim(t, e.o.Store)
}

func TestQueuedCIFixRunWorkSendsBackAsInline(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	e.ciFixScript(t, "failure", ciFixChecks...)
	pub := e.ciFixPublished(t)
	queuedCIFixPass(t, e.env)

	w, c := queuedCIFixClaim(t, e.o.Store)
	out := queuedCIFixRun(t, e.o, w, c)
	if !out.Ran || !strings.Contains(out.Outcome, "ran the CI fixer") {
		t.Fatalf("outcome = %+v; want the CI fixer run", out)
	}
	rsbWantSentBack(t, e, out.Result, pub)
}

func TestQueuedCIFixRunWorkRepublishesOutdatedTree(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	e.ciFixScript(t, "failure", ciFixChecks...)
	old := publishOtherTree(t, e)
	queuedCIFixPass(t, e.env)
	if len(republishedEvents(t, e)) != 0 {
		t.Fatalf("the pass re-published; want it left to the queued work\n%s", e.out)
	}

	w, c := queuedCIFixClaim(t, e.o.Store)
	out := queuedCIFixRun(t, e.o, w, c)
	if !out.Ran || len(out.Result.Republished) != 1 || len(e.fake.Calls()) != 0 {
		t.Fatalf("outcome = %+v, agent calls %d; want re-published without an agent\n%s", out, len(e.fake.Calls()), e.out)
	}
	if evs := republishedEvents(t, e); len(evs) != 1 || evs[0]["sha"] != old {
		t.Fatalf("ci-republished events = %v; want one for %s", evs, old)
	}
	remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID))
	if br, _ := e.o.Store.GetBranch(context.Background(), taskID); remote == old || remote != br.PublishedSHA {
		t.Fatalf("review branch = %s, branch %+v; want a new published commit", remote, br)
	}
	if tk := ciFixStatus(t, e); tk.Status != store.TaskPublished {
		t.Fatalf("status = %s (%s), want published", tk.Status, tk.Reason)
	}
}

func TestQueuedCIFixRunWorkRunsGateFixerAndRepublishes(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q fixed shared.txt", runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"shared.txt": resolved + "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	})
	ctx := context.Background()
	// A published task that a sync restack blocked holds its target: the pass re-gates it, and
	// the gate is red.
	e.o.Cfg.OnPublish = "echo https://example.test/pr/1"
	e.o.Cfg.CheckCmd = "true"
	if _, err := publish.Publish(ctx, publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID}); err != nil {
		t.Fatal(err)
	}
	e.o.Cfg.CheckCmd = "grep -q fixed shared.txt"
	if err := e.o.Store.BlockRestack(ctx, taskID, store.TaskPublished, "sync: restacking onto main failed"); err != nil {
		t.Fatal(err)
	}

	res := queuedCIFixPass(t, e)
	if len(res.Republished) != 0 {
		t.Fatalf("result = %+v; want nothing re-published by the pass\n%s", res, e.out)
	}
	if !strings.HasPrefix(res.Queued[0].Reason, "gate red at ") {
		t.Fatalf("reason = %q, want the red gate", res.Queued[0].Reason)
	}

	w, c := queuedCIFixClaim(t, e.o.Store)
	out := queuedCIFixRun(t, e.o, w, c)
	if !out.Ran || len(out.Result.Fixed) != 1 || len(out.Result.Republished) != 1 || len(out.Result.Blocked) != 0 {
		t.Fatalf("outcome = %+v; want fixed and re-published\n%s", out, e.out)
	}
	var implPrompt string
	for _, call := range e.fake.Calls() {
		if call.Role == runner.RoleImplementer {
			implPrompt = call.Prompt
		}
	}
	if !strings.Contains(implPrompt, "[gate] `grep -q fixed shared.txt` failed") {
		t.Fatalf("fixer prompt does not carry the gate failure:\n%s", implPrompt)
	}
	br, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if got := git(t, e.root, "show", br.PublishedSHA+":shared.txt"); !strings.Contains(got, "fixed") {
		t.Fatalf("re-published shared.txt = %q, want the fix", got)
	}
}

func TestQueuedCIFixRunWorkSkipsTaskWhoseCITurnedGreen(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	e.ciFixScript(t, "failure", ciFixChecks...)
	queuedCIFixPass(t, e.env)
	// CI is re-run and passes before the work runs.
	e.ciFixScript(t, "success")
	e.now = e.now.Add(ciFixInterval)
	e.pass(t)

	w, c := queuedCIFixClaim(t, e.o.Store)
	out := queuedCIFixRun(t, e.o, w, c)
	if out.Ran || !strings.Contains(out.Outcome, "CI is no longer red") {
		t.Fatalf("outcome = %+v; want nothing done because CI is green", out)
	}
	if !strings.Contains(e.out.String(), taskID+": queued CI fixer not run: CI is no longer red") {
		t.Fatalf("output does not say why the work did nothing:\n%s", e.out)
	}
	if tk := ciFixStatus(t, e); tk.Status != store.TaskCIGreen || tk.SentBack {
		t.Fatalf("task = %s sent back %v; want ci-green", tk.Status, tk.SentBack)
	}
	if evs := fixNothingEvents(t, e, CIFixStartedEvent); len(evs) != 0 {
		t.Fatalf("ci-fix-started events = %v; want none", evs)
	}
}

func TestQueuedCIFixRunWorkSkipsTaskThatLanded(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	e.ciFixScript(t, "failure", ciFixChecks...)
	pub := e.ciFixPublished(t)
	queuedCIFixPass(t, e.env)
	// The review merges before the work runs.
	main := git(t, e.root, "rev-parse", "main")
	merge := git(t, e.root, "commit-tree", main+"^{tree}", "-p", main, "-p", pub, "-m", "merge review")
	git(t, e.root, "push", "-q", "origin", merge+":refs/heads/main")

	w, c := queuedCIFixClaim(t, e.o.Store)
	out := queuedCIFixRun(t, e.o, w, c)
	if out.Ran || !strings.Contains(out.Outcome, "landed") {
		t.Fatalf("outcome = %+v; want nothing done because the task landed", out)
	}
	if tk := ciFixStatus(t, e); tk.Status != store.TaskLanded || tk.SentBack {
		t.Fatalf("task = %s sent back %v; want landed", tk.Status, tk.SentBack)
	}
	if evs := fixNothingEvents(t, e, CIFixStartedEvent); len(evs) != 0 || len(e.fake.Calls()) != 0 {
		t.Fatalf("ci-fix-started events = %v, agent calls %d; want none", evs, len(e.fake.Calls()))
	}
}
