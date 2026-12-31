package keeper

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// queuedGatePass restacks g1/a onto a moved main in a pass with QueueWork, which must record
// the moved branch and queue its gate as a gate command of priority 1 on the new head without
// running it. It returns the queued command.
func queuedGatePass(t *testing.T, e *env) store.Command {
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
	if len(res.Queued) != 1 || res.Queued[0].Kind != store.CommandGate || res.Queued[0].TaskID != taskID ||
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
	return onlyGateCommand(t, e, br.HeadSHA)
}

// onlyGateCommand checks that the command queue holds one queued gate command of priority 1 on
// g1/a at head, and returns it.
func onlyGateCommand(t *testing.T, e *env, head string) store.Command {
	t.Helper()
	q, err := e.o.Store.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 1 || q[0].Kind != store.CommandGate || q[0].TaskID != taskID || q[0].Priority != 1 ||
		q[0].State != store.CommandQueued || gateCommit(q[0]) != head {
		t.Fatalf("command queue = %+v; want one queued priority-1 gate command of %s at %s", q, taskID, head)
	}
	return q[0]
}

// queuedPass runs a pass with QueueWork.
func queuedPass(t *testing.T, e *env) Result {
	t.Helper()
	e.o.QueueWork = true
	defer func() { e.o.QueueWork = false }()
	return e.pass(t)
}

func TestKeeperGateLocalRestackQueuesPriorityGateCommandOnHead(t *testing.T) {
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

func TestKeeperGateDoneRepublishesOnNextPass(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{})
	ctx := context.Background()
	pr, err := publish.Publish(ctx, publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	queuedGatePass(t, e)
	if outs := e.runGates(t); len(outs) != 1 || outs[0].Status != store.CommandDone {
		t.Fatalf("gate commands = %+v; want one done", outs)
	}

	res := queuedPass(t, e)
	br, _ := e.o.Store.GetBranch(ctx, taskID)
	if br.GateSHA != br.HeadSHA {
		t.Fatalf("gate_sha = %s, head %s; want the gate recorded at the head\n%s", br.GateSHA, br.HeadSHA, e.out)
	}
	remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID))
	if remote == pr.SHA || remote != br.PublishedSHA {
		t.Fatalf("review branch = %s, first publish %s, recorded %s; want the restacked head re-published\n%s", remote, pr.SHA, br.PublishedSHA, e.out)
	}
	if tk, _ := e.o.Store.GetTask(ctx, taskID); tk.Status != store.TaskPublished {
		t.Fatalf("status = %s (%s), want published", tk.Status, tk.Reason)
	}
	if len(res.Queued) != 0 {
		t.Fatalf("queued = %+v; want nothing queued again", res.Queued)
	}
	// A third pass leaves the re-published task alone.
	if res := queuedPass(t, e); len(res.Queued) != 0 || len(res.Republished) != 0 {
		t.Fatalf("third pass = %+v; want nothing queued or re-published", res)
	}
}

func TestKeeperGateDoneRepublishesWhenTheGateIsRecordedAtTheHeadAlready(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{})
	ctx := context.Background()
	pr, err := publish.Publish(ctx, publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	c := queuedGatePass(t, e)
	if outs := e.runGates(t); len(outs) != 1 || outs[0].Status != store.CommandDone {
		t.Fatalf("gate commands = %+v; want one done", outs)
	}
	// The gate's pass is recorded at the head before the keeper's next pass sees it.
	if err := e.o.Store.SetBranchGate(ctx, taskID, gateCommit(c)); err != nil {
		t.Fatal(err)
	}

	queuedPass(t, e)
	br, _ := e.o.Store.GetBranch(ctx, taskID)
	remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID))
	if remote == pr.SHA || remote != br.PublishedSHA || git(t, e.bare, "rev-parse", remote+"^{tree}") != git(t, e.wt, "rev-parse", br.HeadSHA+"^{tree}") {
		t.Fatalf("review branch = %s, first publish %s, recorded %s, head %s; want the restacked head re-published\n%s",
			remote, pr.SHA, br.PublishedSHA, br.HeadSHA, e.out)
	}
	if res := queuedPass(t, e); len(res.Queued) != 0 || len(res.Republished) != 0 {
		t.Fatalf("third pass = %+v; want nothing queued or re-published", res)
	}
}

func TestKeeperGateFailedRecordsFailureAndQueuesFixer(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q fixed shared.txt", runner.Script{})
	ctx := context.Background()
	queuedGatePass(t, e)
	if outs := e.runGates(t); len(outs) != 1 || outs[0].Status != store.CommandFailed {
		t.Fatalf("gate commands = %+v; want one failed", outs)
	}

	res := queuedPass(t, e)
	br, _ := e.o.Store.GetBranch(ctx, taskID)
	if len(res.Queued) != 1 || res.Queued[0].Kind != store.CommandCIFix || res.Queued[0].Reason != ciFixReasonGate+br.HeadSHA {
		t.Fatalf("queued = %+v; want the ci-fix fixer of the red gate at %s\n%s", res.Queued, br.HeadSHA, e.out)
	}
	q, err := e.o.Store.CommandQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 1 || q[0].Kind != store.CommandCIFix || q[0].TaskID != taskID {
		t.Fatalf("command queue = %+v; want only the queued fixer", q)
	}
	evs, err := e.o.Store.TaskEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	recorded := false
	for _, ev := range evs {
		if strings.Contains(string(ev.Data), "grep -q fixed shared.txt") {
			recorded = true
		}
	}
	if !recorded {
		t.Fatalf("no event records the gate failure for the fixer: %+v", evs)
	}
	if len(e.fake.Calls()) != 0 {
		t.Fatalf("agent calls = %d; want the fixer queued, not run", len(e.fake.Calls()))
	}
	// The next pass does not queue the fixer of the same red gate again.
	if res := queuedPass(t, e); len(res.Queued) != 0 {
		t.Fatalf("queued = %+v; want nothing queued again", res.Queued)
	}
}

func TestKeeperGateSkippedIsQueuedAgainWhenStillNeeded(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{})
	ctx := context.Background()
	first := queuedGatePass(t, e)
	c := store.NewClaimer("gate")
	cmd, ok, err := e.o.Store.ClaimCommand(ctx, c, first.QueuedAt, store.ClaimFilter{Kinds: []string{store.CommandGate}})
	if err != nil || !ok || cmd.ID != first.ID {
		t.Fatalf("claim = %+v, %v, %v; want gate command %d", cmd, ok, err, first.ID)
	}
	if err := e.o.Store.SkipCommand(ctx, cmd.ID, "skipped by the test", first.QueuedAt); err != nil {
		t.Fatal(err)
	}

	res := queuedPass(t, e)
	br, _ := e.o.Store.GetBranch(ctx, taskID)
	again := onlyGateCommand(t, e, br.HeadSHA)
	if again.ID == first.ID || len(res.Queued) != 1 || res.Queued[0].ID != again.ID {
		t.Fatalf("queued = %+v, command %d (first %d); want the gate queued again\n%s", res.Queued, again.ID, first.ID, e.out)
	}
}

func TestKeeperGateFailedWithoutResultIsQueuedAgainWithoutFailingThePass(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{})
	ctx := context.Background()
	first := queuedGatePass(t, e)
	c := store.NewClaimer("gate")
	cmd, ok, err := e.o.Store.ClaimCommand(ctx, c, first.QueuedAt, store.ClaimFilter{Kinds: []string{store.CommandGate}})
	if err != nil || !ok || cmd.ID != first.ID {
		t.Fatalf("claim = %+v, %v, %v; want gate command %d", cmd, ok, err, first.ID)
	}
	// The gate could not run (no gate host): it failed with no result file.
	if err := e.o.Store.FinishCommand(ctx, cmd.ID, store.CommandFailed, "no gate host", "", first.QueuedAt); err != nil {
		t.Fatal(err)
	}

	res := queuedPass(t, e)
	br, _ := e.o.Store.GetBranch(ctx, taskID)
	again := onlyGateCommand(t, e, br.HeadSHA)
	if again.ID == first.ID || len(res.Queued) != 1 || res.Queued[0].ID != again.ID {
		t.Fatalf("queued = %+v, command %d (first %d); want the gate queued again\n%s", res.Queued, again.ID, first.ID, e.out)
	}
	if len(e.fake.Calls()) != 0 {
		t.Fatalf("agent calls = %d; want no fixer for a gate that did not run", len(e.fake.Calls()))
	}
	if !strings.Contains(e.out.String(), "failed without a gate result") {
		t.Fatalf("output does not say why the gate is queued again:\n%s", e.out)
	}
}

func TestKeeperGateSyncRegateQueuesPriorityGateCommand(t *testing.T) {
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
	res := queuedPass(t, e)

	br, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if br.HeadSHA == e.head || br.StartSHA != tip || br.HeadSHA != git(t, e.wt, "rev-parse", "HEAD") {
		t.Fatalf("branch = %+v; want the restacked head recorded onto %s\n%s", br, tip, e.out)
	}
	if len(res.Queued) != 1 || res.Queued[0].Kind != store.CommandGate || res.Queued[0].TaskID != taskID ||
		!res.Queued[0].Queued || res.Queued[0].Reason != "restacked to "+br.HeadSHA {
		t.Fatalf("queued = %+v; want the gate of %s at %s\n%s", res.Queued, taskID, br.HeadSHA, e.out)
	}
	if len(res.Sync.Restacked) != 1 || len(res.Rebased) != 0 {
		t.Fatalf("result = %+v; want the task restacked by the sync, not the keeper\n%s", res, e.out)
	}
	if len(res.Republished) != 0 || len(res.Sync.Republished) != 0 {
		t.Fatalf("result = %+v; want nothing re-published in the pass\n%s", res, e.out)
	}
	if remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID)); remote != pr.SHA {
		t.Fatalf("review branch = %s; want it left at %s until the gate runs", remote, pr.SHA)
	}
	onlyGateCommand(t, e, br.HeadSHA)

	// The gate passes: the next pass re-publishes the task.
	if outs := e.runGates(t); len(outs) != 1 || outs[0].Status != store.CommandDone {
		t.Fatalf("gate commands = %+v; want one done", outs)
	}
	queuedPass(t, e)
	br, _ = e.o.Store.GetBranch(ctx, taskID)
	if remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID)); remote == pr.SHA || remote != br.PublishedSHA {
		t.Fatalf("review branch = %s, first publish %s; want the restacked head re-published\n%s", remote, pr.SHA, e.out)
	}
}

func TestKeeperGateInlineRunsSynchronouslyWithoutCommand(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{})
	ctx := context.Background()
	tip := e.moveMain(t, "shared.txt", mainSide)
	e.recordResolution(t, tip)
	res := e.pass(t)
	br, _ := e.o.Store.GetBranch(ctx, taskID)
	if br.HeadSHA == e.head || br.GateSHA != br.HeadSHA {
		t.Fatalf("branch = %+v; want the restacked head gated in the pass\n%s", br, e.out)
	}
	if n := e.keeperGates(t); n != 1 || len(res.Queued) != 0 {
		t.Fatalf("keeper gates = %d, queued %+v; want the gate run inline once", n, res.Queued)
	}
	if q, err := e.o.Store.CommandQueue(ctx); err != nil || len(q) != 0 {
		t.Fatalf("command queue = %+v, %v; want no gate command", q, err)
	}
}

func TestKeeperGateSkippedSyncRegateIsQueuedAgainWithRestackGateCI(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{})
	ctx := context.Background()
	pr, err := publish.Publish(ctx, publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	status, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: "pending", URL: "https://example.test/pr/1", Checks: []hook.StatusCheck{}})
	if err != nil {
		t.Fatal(err)
	}
	statusFile := filepath.Join(t.TempDir(), "status.json")
	if err := os.WriteFile(statusFile, append(status, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	// CI answers pending, and restack_gate = "ci": the keeper's own restacks defer to CI, but
	// the sync re-gates locally.
	e.o.Cfg.Status = `in=$(cat); case "$in" in *'"pr-state"'*) echo '{"schema":"mill/pr-state@1","state":"open","number":1,"target":"main","url":"https://example.test/pr/1"}';; *'"pr-comments"'*) exit 64;; *) cat '` + statusFile + `';; esac`
	e.o.Cfg.RestackGate = "ci"
	if !e.o.Cfg.RestackGateCI() {
		t.Fatal("restack_gate = ci is not in effect")
	}
	if err := e.o.Store.BlockRestack(ctx, taskID, store.TaskPublished, "an earlier restack failed"); err != nil {
		t.Fatal(err)
	}
	e.moveMain(t, "other.txt", "other\n")
	queuedPass(t, e)
	br, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	first := onlyGateCommand(t, e, br.HeadSHA)

	c := store.NewClaimer("gate")
	cmd, ok, err := e.o.Store.ClaimCommand(ctx, c, first.QueuedAt, store.ClaimFilter{Kinds: []string{store.CommandGate}})
	if err != nil || !ok || cmd.ID != first.ID {
		t.Fatalf("claim = %+v, %v, %v; want gate command %d", cmd, ok, err, first.ID)
	}
	if err := e.o.Store.SkipCommand(ctx, cmd.ID, "skipped by the test", first.QueuedAt); err != nil {
		t.Fatal(err)
	}

	res := queuedPass(t, e)
	again := onlyGateCommand(t, e, br.HeadSHA)
	if again.ID == first.ID || len(res.Queued) != 1 || res.Queued[0].ID != again.ID {
		t.Fatalf("queued = %+v, command %d (first %d); want the skipped sync re-gate queued again\n%s", res.Queued, again.ID, first.ID, e.out)
	}

	// It passes: the next pass re-publishes the task.
	if outs := e.runGates(t); len(outs) != 1 || outs[0].Status != store.CommandDone {
		t.Fatalf("gate commands = %+v; want one done", outs)
	}
	queuedPass(t, e)
	br, _ = e.o.Store.GetBranch(ctx, taskID)
	if remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID)); remote == pr.SHA || remote != br.PublishedSHA || br.GateSHA != br.HeadSHA {
		t.Fatalf("review branch = %s, first publish %s, branch %+v; want the gated head re-published\n%s", remote, pr.SHA, br, e.out)
	}
}

func TestKeeperGateReadyLeavesHeadMovedPastItsGateBeforeItsRegateIsQueued(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	r.publishA(t, store.TaskCIGreen)
	ctx := context.Background()
	old := kpsBranch(t, r.env)
	// The head moved past its gate (a restack recorded it), and its re-gate is not queued yet.
	head := writeCommit(t, old.Worktree, "more.txt", "more\n", "more work")
	br := old
	br.HeadSHA, br.GateSHA = head, old.HeadSHA
	if err := r.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	r.o.QueueWork = true

	r.readyPass(t)
	if got := kpsBranch(t, r.env).PublishedSHA; got != old.PublishedSHA {
		t.Fatalf("published commit moved to %s; want the ungated head %s left for its re-gate\n%s", got, strx.Short(head), r.out)
	}
	if strings.Contains(r.out.String(), "published tree differs from head") {
		t.Fatalf("the ready check re-publishes the ungated head:\n%s", r.out)
	}
}
