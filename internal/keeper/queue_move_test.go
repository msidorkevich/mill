package keeper

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// kdmSetup is setup with the task approved at attempt 1 and conflicting with main since.
func kdmSetup(t *testing.T, script runner.Script) *env {
	t.Helper()
	e := setup(t, "grep -q 'main task' shared.txt", script)
	if err := e.o.Store.ApproveTask(context.Background(), taskID, 1); err != nil {
		t.Fatal(err)
	}
	e.moveMain(t, "shared.txt", mainSide)
	return e
}

// kdmDrain runs only the queue step of a pass, so that no earlier step has moved the task.
func kdmDrain(t *testing.T, e *env) Result {
	t.Helper()
	o := e.o
	o.Claimer = store.NewClaimer("keep")
	res := Result{}
	k := &keeper{Options: o, upstream: o.Cfg.Remote + "/" + o.Cfg.BaseBranch, res: &res, recheck: &mergeRecheck{}, fanInBad: map[string]bool{}}
	if err := k.queue(context.Background()); err != nil {
		t.Fatalf("queue: %v\n%s", err, e.out)
	}
	return res
}

func kdmResolves() runner.Script {
	return runner.Script{
		runner.RoleResolver: {resolverStep(map[string]string{"shared.txt": resolved})},
		runner.RoleVerifier: {verdictStep("pass")},
	}
}

func kdmTask(t *testing.T, e *env) store.Task {
	t.Helper()
	tk, err := e.o.Store.GetTask(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func kdmWantPublished(t *testing.T, e *env, res Result) {
	t.Helper()
	if tk := kdmTask(t, e); tk.Status != store.TaskPublished {
		t.Fatalf("status = %s (%s), want published; result = %+v\n%s", tk.Status, tk.Reason, res, e.out)
	}
	if got := git(t, e.bare, "show", "refs/heads/review/"+taskID+":shared.txt"); got != strings.TrimSpace(resolved) {
		t.Errorf("published shared.txt = %q, want the resolution", got)
	}
}

func TestQueueResolvesPublishConflictAndPublishes(t *testing.T) {
	t.Parallel()
	e := kdmSetup(t, kdmResolves())
	res := kdmDrain(t, e)
	if len(res.Queue.Published) != 1 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	kdmWantPublished(t, e, res)
	origins := e.keepResolveOrigins(t)
	for _, role := range []string{"resolver", "verifier"} {
		if got := origins[role]; len(got) == 0 || got[len(got)-1] != store.OriginKeepResolve {
			t.Errorf("%s attempt origins = %v, want the last %s", role, got, store.OriginKeepResolve)
		}
	}
}

func TestPassPublishesApprovedConflictingTaskFromQueue(t *testing.T) {
	t.Parallel()
	e := kdmSetup(t, kdmResolves())
	res := e.pass(t)
	kdmWantPublished(t, e, res)
}

func TestQueueDrainMoveWaitsForAgentSlot(t *testing.T) {
	t.Parallel()
	e := kdmSetup(t, kdmResolves())
	g := &kslotGate{}
	kslotInstall(e, g)

	res := e.pass(t)
	if n := len(e.fake.Calls()); n != 0 {
		t.Fatalf("agent calls = %d, want none\n%s", n, e.out)
	}
	if len(res.Queue.Waiting) != 1 || res.Queue.Waiting[0].TaskID != taskID || !strings.Contains(res.Queue.Waiting[0].Reason, "max_parallel") || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if want := taskID + ": approved, waiting: conflicts with the base branch"; !strings.Contains(e.out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, e.out)
	}
	if tk := kdmTask(t, e); tk.Status != store.TaskVerified || !tk.Approved {
		t.Fatalf("task = %s approved=%v, want approved and queued", tk.Status, tk.Approved)
	}

	g.free = true
	res = e.pass(t)
	kdmWantPublished(t, e, res)
}

func TestQueueDrainMoveFailureBlocksWithResolverFailure(t *testing.T) {
	t.Parallel()
	e := kdmSetup(t, runner.Script{runner.RoleResolver: {resolverStep(nil)}})
	res := kdmDrain(t, e)
	tk := kdmTask(t, e)
	if tk.Status != store.TaskBlocked || !strings.Contains(tk.Reason, "resolver") || tk.RestackBlockedFrom != "" || tk.PublishBlocked != 1 {
		t.Fatalf("task = %s (%q) restack blocked from %q publish blocked %d\n%s", tk.Status, tk.Reason, tk.RestackBlockedFrom, tk.PublishBlocked, e.out)
	}
	if len(res.Blocked) != 1 || res.Blocked[0].Reason != tk.Reason || len(res.Queue.Published) != 0 {
		t.Fatalf("result = %+v", res)
	}
}

func TestQueueDrainMoveVerifierRejectionSendsTaskBack(t *testing.T) {
	t.Parallel()
	e := kdmSetup(t, runner.Script{
		runner.RoleResolver: {resolverStep(map[string]string{"shared.txt": resolved})},
		runner.RoleVerifier: {{Output: json.RawMessage(`{"verdict":"fail","summary":"the resolution drops a line","findings":[{"source":"verifier","file":"shared.txt","issue":"the main side is lost"}]}`)}},
	})
	res := kdmDrain(t, e)
	tk := kdmTask(t, e)
	if tk.Status != store.TaskPending || !strings.HasPrefix(tk.Reason, "the verifier rejected the rebase onto") || tk.RestackBlockedFrom != "" {
		t.Fatalf("task = %s (%q) restack blocked from %q, want pending and sent back\n%s", tk.Status, tk.Reason, tk.RestackBlockedFrom, e.out)
	}
	if len(res.Queue.Published) != 0 {
		t.Fatalf("result = %+v", res)
	}
	e.assertUnchanged(t)
}

func TestQueueWithoutPipelineRunsNoAgent(t *testing.T) {
	t.Parallel()
	e := kdmSetup(t, kdmResolves())
	e.o.Pipeline = nil
	res := kdmDrain(t, e)
	if n := len(e.fake.Calls()); n != 0 {
		t.Fatalf("agent calls = %d, want none\n%s", n, e.out)
	}
	if tk := kdmTask(t, e); tk.Status != store.TaskBlocked || len(res.Queue.Published) != 0 {
		t.Fatalf("task = %s, result = %+v, want blocked", tk.Status, res)
	}
}
