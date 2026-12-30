package keeper

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// queuedGatePass restacks g1/a onto a moved main in a pass with QueueWork, which must record
// the moved branch and queue its gate without running it. It returns the queued item, claimed
// by a new claimer as a worker would, with the claimer.
func queuedGatePass(t *testing.T, e *env) (store.Command, store.Claimer) {
	t.Helper()
	ctx := context.Background()
	tip := e.moveMain(t, "shared.txt", mainSide)
	e.recordResolution(t, tip)
	e.o.QueueWork = true
	res := e.pass(t)
	e.o.QueueWork = false

	br, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if br.HeadSHA == e.head || br.StartSHA != tip || br.HeadSHA != git(t, e.wt, "rev-parse", "HEAD") {
		t.Fatalf("branch = %+v; want the restacked head recorded onto %s\n%s", br, tip, e.out)
	}
	if len(res.Queued) != 1 || res.Queued[0].Kind != store.CommandKeeperGate || res.Queued[0].TaskID != taskID ||
		!res.Queued[0].Queued || res.Queued[0].Reason != "restacked to "+br.HeadSHA {
		t.Fatalf("queued = %+v; want the gate of %s at %s\n%s", res.Queued, taskID, br.HeadSHA, e.out)
	}
	if n := e.keeperGates(t); n != 0 || len(res.Republished) != 0 || len(res.Fixed) != 0 || len(res.Blocked) != 0 || len(e.fake.Calls()) != 0 {
		t.Fatalf("keeper gates = %d, agent calls %d, result = %+v; want nothing gated, fixed or re-published in the pass\n%s",
			n, len(e.fake.Calls()), res, e.out)
	}
	if br.GateSHA == br.HeadSHA {
		t.Fatalf("gate_sha = head %s; want the gate not recorded before it runs", br.GateSHA)
	}
	if !strings.Contains(e.out.String(), "queued gate for "+taskID) {
		t.Fatalf("output does not report the queued gate:\n%s", e.out)
	}

	q, err := e.o.Store.CommandQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 1 || q[0].ID != res.Queued[0].ID || q[0].State != store.CommandQueued {
		t.Fatalf("keeper work queue = %+v; want the one queued gate item", q)
	}
	c := store.NewClaimer("keep")
	w, ok, err := e.o.Store.ClaimCommand(ctx, c, q[0].QueuedAt)
	if err != nil || !ok || w.ID != q[0].ID {
		t.Fatalf("claim keeper work = %+v, %v, %v; want item %d", w, ok, err, q[0].ID)
	}
	return w, c
}

// queuedGateRun runs the claimed item w with claimer c.
func queuedGateRun(t *testing.T, e *env, w store.Command, c store.Claimer) WorkOutcome {
	t.Helper()
	o := e.o
	o.Claimer = c
	out, err := RunWork(context.Background(), o, w)
	if err != nil {
		t.Fatalf("RunWork: %v\n%s", err, e.out)
	}
	return out
}

func TestQueuedGatePassQueuesRestackedTaskWithoutGating(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{})
	pr, err := publish.Publish(context.Background(), publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	queuedGatePass(t, e)
	if remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID)); remote != pr.SHA {
		t.Fatalf("review branch = %s; want it left at %s until the gate runs", remote, pr.SHA)
	}
}

func TestQueuedGateRunWorkGatesAndRepublishesOnGreen(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{})
	ctx := context.Background()
	pr, err := publish.Publish(ctx, publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	w, c := queuedGatePass(t, e)

	out := queuedGateRun(t, e, w, c)
	if !out.Ran || !strings.Contains(out.Outcome, "re-published") || len(out.Result.Republished) != 1 {
		t.Fatalf("outcome = %+v; want the gate run and the task re-published\n%s", out, e.out)
	}
	if n := e.keeperGates(t); n != 1 {
		t.Fatalf("keeper gates = %d, want 1", n)
	}
	br, _ := e.o.Store.GetBranch(ctx, taskID)
	if br.GateSHA != br.HeadSHA {
		t.Fatalf("gate_sha = %s, head %s; want the gate recorded at the head", br.GateSHA, br.HeadSHA)
	}
	remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID))
	if remote == pr.SHA || remote != br.PublishedSHA {
		t.Fatalf("review branch = %s, first publish %s, recorded %s; want the restacked head re-published", remote, pr.SHA, br.PublishedSHA)
	}
	if tk, _ := e.o.Store.GetTask(ctx, taskID); tk.Status != store.TaskPublished {
		t.Fatalf("status = %s (%s), want published", tk.Status, tk.Reason)
	}
}

func TestQueuedGateRunWorkRunsFixerOnRed(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q fixed shared.txt", runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"shared.txt": resolved + "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	})
	w, c := queuedGatePass(t, e)

	out := queuedGateRun(t, e, w, c)
	if !out.Ran || !strings.Contains(out.Outcome, "ran the fixer, fixed") || len(out.Result.Fixed) != 1 || out.Result.Fixed[0] != taskID {
		t.Fatalf("outcome = %+v; want the fixer run on the red gate\n%s", out, e.out)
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
	if tk, _ := e.o.Store.GetTask(context.Background(), taskID); tk.Status != store.TaskVerified {
		t.Fatalf("status = %s (%s), want verified", tk.Status, tk.Reason)
	}
}

func TestQueuedGateRunWorkDropsTaskThatLanded(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{})
	w, c := queuedGatePass(t, e)
	storetest.SetStatus(t, e.o.Store, taskID, store.TaskLanded)

	out := queuedGateRun(t, e, w, c)
	if out.Ran || out.Outcome != "the task landed meanwhile" {
		t.Fatalf("outcome = %+v; want the item dropped because the task landed", out)
	}
	if n := e.keeperGates(t); n != 0 {
		t.Fatalf("keeper gates = %d, want none", n)
	}
}

func TestQueuedGateRunWorkDropsTaskWhoseHeadMoved(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{})
	ctx := context.Background()
	w, c := queuedGatePass(t, e)
	br, _ := e.o.Store.GetBranch(ctx, taskID)
	br.HeadSHA = writeCommit(t, e.wt, "other.txt", "more\n", "more work on a")
	if err := e.o.Store.SetBranchHead(ctx, br); err != nil {
		t.Fatal(err)
	}

	out := queuedGateRun(t, e, w, c)
	if out.Ran || !strings.Contains(out.Outcome, "its head moved from") {
		t.Fatalf("outcome = %+v; want the item dropped because the head moved", out)
	}
	if n := e.keeperGates(t); n != 0 {
		t.Fatalf("keeper gates = %d, want none", n)
	}
}

func TestQueuedGateChildWaitsForParentCommand(t *testing.T) {
	t.Parallel()
	e := setupWith(t, "true", runner.Script{}, taskspec.Spec{ID: "c", Title: "Task c", Kind: "implement", Spec: "on a",
		Acceptance: []string{"c works"}, Owns: []string{}, DependsOn: []string{"a"}, Size: "S"})
	ctx := context.Background()
	s := e.o.Store
	child := "g1/c"
	if deps, err := s.TaskDeps(ctx, child); err != nil || len(deps) != 1 || deps[0] != taskID {
		t.Fatalf("deps of %s = %v, %v; want [%s]", child, deps, err, taskID)
	}
	t0 := time.Unix(100, 0)
	// The child's gate is queued before its parent's work, so it is the oldest item.
	gid, queued, err := s.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandKeeperGate, TaskID: child, Reason: "restacked to " + e.head}, t0)
	if err != nil || !queued {
		t.Fatalf("queue the child's gate = %v, %v", queued, err)
	}
	pid, queued, err := s.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandCIFix, TaskID: taskID, Reason: "CI failed at " + e.head}, t0.Add(time.Second))
	if err != nil || !queued {
		t.Fatalf("queue the parent's work = %v, %v", queued, err)
	}

	// The parent's queued work goes first; the child's gate waits while it runs.
	pc := store.NewClaimer("keep")
	w, ok, err := s.ClaimCommand(ctx, pc, t0.Add(2*time.Second))
	if err != nil || !ok || w.ID != pid {
		t.Fatalf("claim = %+v, %v, %v; want the parent's item %d, not the child's gate %d", w, ok, err, pid, gid)
	}
	cc := store.NewClaimer("keep")
	if w, ok, err := s.ClaimCommand(ctx, cc, t0.Add(3*time.Second)); err != nil || ok {
		t.Fatalf("claim = %+v, %v, %v; want nothing while the parent's work runs", w, ok, err)
	}

	// A gate item of the child that is run while its parent's work runs is left alone.
	out := queuedGateRun(t, e, store.Command{ID: gid, Kind: store.CommandKeeperGate, TaskID: child, Reason: "restacked to " + e.head,
		State: store.CommandRunning, Holder: cc.Owner}, cc)
	if out.Ran || !strings.Contains(out.Outcome, "its parent "+taskID+" has keeper work queued or running") {
		t.Fatalf("outcome = %+v; want the child's gate not run while its parent has keeper work", out)
	}

	// Once the parent's work is done, the child's gate is taken.
	if err := s.FinishCommand(ctx, pid, store.CommandDone, "done", "", t0.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	if w, ok, err := s.ClaimCommand(ctx, cc, t0.Add(5*time.Second)); err != nil || !ok || w.ID != gid {
		t.Fatalf("claim = %+v, %v, %v; want the child's gate %d once its parent's work is done", w, ok, err, gid)
	}
}

func TestQueuedGateSyncRestackOfPublishedTaskQueuesItsGate(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{})
	ctx := context.Background()
	pr, err := publish.Publish(ctx, publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	// An earlier restack blocked the published task, and main moves without a conflict: the
	// sync restacks it again (the keeper restacks only through the resolver).
	if err := e.o.Store.BlockRestack(ctx, taskID, store.TaskPublished, "an earlier restack failed"); err != nil {
		t.Fatal(err)
	}
	tip := e.moveMain(t, "other.txt", "other\n")
	e.o.QueueWork = true
	res := e.pass(t)
	e.o.QueueWork = false

	br, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if br.HeadSHA == e.head || br.StartSHA != tip || br.HeadSHA != git(t, e.wt, "rev-parse", "HEAD") {
		t.Fatalf("branch = %+v; want the restacked head recorded onto %s\n%s", br, tip, e.out)
	}
	if len(res.Queued) != 1 || res.Queued[0].Kind != store.CommandKeeperGate || res.Queued[0].TaskID != taskID ||
		!res.Queued[0].Queued || res.Queued[0].Reason != "restacked to "+br.HeadSHA {
		t.Fatalf("queued = %+v; want the gate of %s at %s\n%s", res.Queued, taskID, br.HeadSHA, e.out)
	}
	if len(res.Sync.Restacked) != 1 || len(res.Rebased) != 0 {
		t.Fatalf("result = %+v; want the task restacked by the sync, not the keeper\n%s", res, e.out)
	}
	if n := e.keeperGates(t); n != 0 || len(res.Republished) != 0 || len(res.Fixed) != 0 || len(res.Blocked) != 0 ||
		len(res.Sync.Republished) != 0 || len(e.fake.Calls()) != 0 {
		t.Fatalf("keeper gates = %d, agent calls %d, result = %+v; want nothing gated or re-published in the pass\n%s",
			n, len(e.fake.Calls()), res, e.out)
	}
	if br.GateSHA == br.HeadSHA {
		t.Fatalf("gate_sha = head %s; want the gate not recorded before it runs", br.GateSHA)
	}
	if remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID)); remote != pr.SHA {
		t.Fatalf("review branch = %s; want it left at %s until the gate runs", remote, pr.SHA)
	}

	q, err := e.o.Store.CommandQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 1 || q[0].ID != res.Queued[0].ID || q[0].State != store.CommandQueued {
		t.Fatalf("keeper work queue = %+v; want the one queued gate item", q)
	}
	c := store.NewClaimer("keep")
	w, ok, err := e.o.Store.ClaimCommand(ctx, c, q[0].QueuedAt)
	if err != nil || !ok || w.ID != q[0].ID {
		t.Fatalf("claim keeper work = %+v, %v, %v; want item %d", w, ok, err, q[0].ID)
	}

	out := queuedGateRun(t, e, w, c)
	if !out.Ran || !strings.Contains(out.Outcome, "re-published") || len(out.Result.Republished) != 1 {
		t.Fatalf("outcome = %+v; want the gate run and the task re-published\n%s", out, e.out)
	}
	if n := e.keeperGates(t); n != 1 {
		t.Fatalf("keeper gates = %d, want 1", n)
	}
	br, _ = e.o.Store.GetBranch(ctx, taskID)
	if br.GateSHA != br.HeadSHA {
		t.Fatalf("gate_sha = %s, head %s; want the gate recorded at the head", br.GateSHA, br.HeadSHA)
	}
	remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID))
	if remote == pr.SHA || remote != br.PublishedSHA {
		t.Fatalf("review branch = %s, first publish %s, recorded %s; want the restacked head re-published", remote, pr.SHA, br.PublishedSHA)
	}
	if tk, _ := e.o.Store.GetTask(ctx, taskID); tk.Status != store.TaskPublished {
		t.Fatalf("status = %s (%s), want published", tk.Status, tk.Reason)
	}
}
