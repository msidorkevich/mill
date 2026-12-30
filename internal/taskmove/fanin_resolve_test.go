package taskmove

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// tmsResolvedShared is a resolver turn that resolves shared.txt.
var tmsResolvedShared = runner.Step{Output: json.RawMessage(`{"summary":"kept both sides","resolved":["shared.txt"]}`),
	Files: map[string]string{"shared.txt": "both\n"}}

// tmsVerdict is a verifier turn with the given verdict.
func tmsVerdict(verdict string) runner.Step {
	return runner.Step{Output: json.RawMessage(`{"verdict":"` + verdict + `","summary":"checked","findings":[]}`)}
}

// tmsFanInConflict is the fan-in task c whose dependencies a and b both change shared.txt, so
// merging them conflicts; the resolver and verifier follow script.
func tmsFanInConflict(t *testing.T, script runner.Script) *tmsEnv {
	t.Helper()
	e := tmsFanInSetup(t, "shared.txt")
	e.fake = runner.NewFake(script)
	e.rv.Pipeline.Runner = e.fake
	return e
}

// tmsRoles lists the roles of the runner calls of e.
func (e *tmsEnv) tmsRoles() []string {
	var roles []string
	for _, c := range e.fake.Calls() {
		roles = append(roles, string(c.Role))
	}
	return roles
}

func TestMoveFanInConflictIsResolvedAndChecked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := tmsFanInConflict(t, runner.Script{
		runner.RoleResolver: {tmsResolvedShared},
		runner.RoleVerifier: {tmsVerdict("pass")},
	})
	before, err := e.s.GetBranch(ctx, tmsFanIn)
	if err != nil {
		t.Fatal(err)
	}
	mr, err := e.tmsMove(t, tmsFanIn)
	if err != nil {
		t.Fatal(err)
	}
	if !mr.Resolved || !mr.Restacked {
		t.Errorf("result = %+v, want a resolved fan-in restack", mr)
	}
	if got := strings.Join(e.tmsRoles(), ","); got != string(runner.RoleResolver)+","+string(runner.RoleVerifier) {
		t.Errorf("runner calls = %s, want the resolver then the verifier", got)
	}
	br, err := e.s.GetBranch(ctx, tmsFanIn)
	if err != nil {
		t.Fatal(err)
	}
	head := git(t, e.wt, "rev-parse", "HEAD")
	if br.HeadSHA != head || br.HeadSHA == before.HeadSHA || br.StartSHA == before.StartSHA ||
		br.StartSHA != mr.NewStart || br.HeadSHA != mr.NewHead || br.GateSHA != head {
		t.Errorf("branch row = %+v, want the new start %s and head %s (gated)", br, mr.NewStart, head)
	}
	if got := git(t, e.wt, "show", "HEAD:shared.txt"); got != "both" {
		t.Errorf("shared.txt = %q, want the resolution", got)
	}
	evs, err := e.s.Events(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range evs {
		found = found || (ev.Kind == "task-rebased" && ev.TaskID == tmsFanIn)
	}
	if !found {
		t.Errorf("no task-rebased event for %s", tmsFanIn)
	}
}

func TestMoveFanInConflictRerereResolvedRunsNoResolver(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := tmsFanInConflict(t, runner.Script{
		runner.RoleResolver: {tmsResolvedShared},
		runner.RoleVerifier: {tmsVerdict("pass")},
	})
	before, err := e.s.GetBranch(ctx, tmsFanIn)
	if err != nil {
		t.Fatal(err)
	}
	// The first move records the resolution with rerere; put the branch back and move again.
	if _, err := e.tmsMove(t, tmsFanIn); err != nil {
		t.Fatal(err)
	}
	git(t, e.wt, "reset", "-q", "--hard", before.HeadSHA)
	if err := e.s.SaveBranch(ctx, before); err != nil {
		t.Fatal(err)
	}
	calls := len(e.fake.Calls())
	asked := 0
	e.rv.TryAgent = func(string) (func(), bool) {
		asked++
		return nil, false
	}

	mr, err := e.tmsMove(t, tmsFanIn)
	if err != nil {
		t.Fatal(err)
	}
	if len(e.fake.Calls()) != calls || asked != 0 || mr.Resolved {
		t.Errorf("runner calls %d -> %d, slot asked %d times, result %+v; want no agent", calls, len(e.fake.Calls()), asked, mr)
	}
	if got := git(t, e.wt, "show", "HEAD:shared.txt"); got != "both" || mr.NewHead == before.HeadSHA {
		t.Errorf("shared.txt = %q at %s, want the recorded resolution at a new head", got, mr.NewHead)
	}
}

// tmsAssertFanInBlocked checks the move failed with a *BlockedError, left the fan-in branch at
// its old head and blocked the task with a reason naming step and shared.txt.
func tmsAssertFanInBlocked(t *testing.T, e *tmsEnv, before store.Branch, err error, step string) {
	t.Helper()
	ctx := context.Background()
	var be *BlockedError
	if !errors.As(err, &be) || be.SentBack {
		t.Fatalf("Move = %v, want a *BlockedError", err)
	}
	tk, err := e.s.GetTask(ctx, tmsFanIn)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked || !strings.Contains(tk.Reason, step) || tk.Reason != be.Reason {
		t.Errorf("task = %s: %q, want blocked naming %q (error %q)", tk.Status, tk.Reason, step, be.Reason)
	}
	br, err := e.s.GetBranch(ctx, tmsFanIn)
	if err != nil {
		t.Fatal(err)
	}
	if br.HeadSHA != before.HeadSHA || br.StartSHA != before.StartSHA {
		t.Errorf("branch row = %+v, want the old %+v", br, before)
	}
	if head := git(t, e.wt, "rev-parse", "HEAD"); head != before.HeadSHA {
		t.Errorf("head = %s, want the old head %s", head, before.HeadSHA)
	}
	if st := git(t, e.wt, "status", "--porcelain"); st != "" {
		t.Errorf("worktree not clean: %q", st)
	}
}

func TestMoveFanInResolverFailureBlocksTaskAndKeepsBranch(t *testing.T) {
	t.Parallel()
	// The resolver changes nothing: the conflict markers are left.
	e := tmsFanInConflict(t, runner.Script{
		runner.RoleResolver: {{Output: json.RawMessage(`{"summary":"gave up","resolved":[]}`)}},
	})
	before, err := e.s.GetBranch(context.Background(), tmsFanIn)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.tmsMove(t, tmsFanIn)
	tmsAssertFanInBlocked(t, e, before, err, "the resolver (merging g1/a) in shared.txt")
}

func TestMoveFanInRedGateBlocksTaskAndKeepsBranch(t *testing.T) {
	t.Parallel()
	e := tmsFanInConflict(t, runner.Script{
		runner.RoleResolver: {tmsResolvedShared},
		runner.RoleVerifier: {tmsVerdict("pass")},
	})
	e.cfg.CheckCmd = "false"
	before, err := e.s.GetBranch(context.Background(), tmsFanIn)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.tmsMove(t, tmsFanIn)
	tmsAssertFanInBlocked(t, e, before, err, "failed at the gate")
	if got := e.tmsRoles(); len(got) != 1 || got[0] != string(runner.RoleResolver) {
		t.Errorf("runner calls = %v, want only the resolver", got)
	}
}

func TestMoveFanInVerifierRejectionSendsTaskBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := tmsFanInConflict(t, runner.Script{
		runner.RoleResolver: {tmsResolvedShared},
		runner.RoleVerifier: {{Output: json.RawMessage(`{"verdict":"fail","summary":"the resolution drops a change",` +
			`"findings":[{"source":"verifier","file":"shared.txt","issue":"b's line is gone"}]}`)}},
	})
	before, err := e.s.GetBranch(ctx, tmsFanIn)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.tmsMove(t, tmsFanIn)
	var be *BlockedError
	if !errors.As(err, &be) || !be.SentBack {
		t.Fatalf("Move = %v, want a *BlockedError that sent the task back", err)
	}
	tk, err := e.s.GetTask(ctx, tmsFanIn)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskPending || !strings.HasPrefix(tk.Reason, "the verifier rejected the rebase onto") {
		t.Errorf("task = %s: %q, want pending and sent back", tk.Status, tk.Reason)
	}
	if head := git(t, e.wt, "rev-parse", "HEAD"); head != before.HeadSHA {
		t.Errorf("head = %s, want the old head %s", head, before.HeadSHA)
	}
}

func TestMoveFanInWithoutAgentSlotLeavesTaskUnchanged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := tmsFanInConflict(t, runner.Script{})
	beforeTask, err := e.s.GetTask(ctx, tmsFanIn)
	if err != nil {
		t.Fatal(err)
	}
	before, err := e.s.GetBranch(ctx, tmsFanIn)
	if err != nil {
		t.Fatal(err)
	}
	e.rv.TryAgent = func(string) (func(), bool) { return nil, false }

	if _, err := e.tmsMove(t, tmsFanIn); !errors.Is(err, ErrNoAgentSlot) {
		t.Fatalf("Move = %v, want ErrNoAgentSlot", err)
	}
	tk, err := e.s.GetTask(ctx, tmsFanIn)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != beforeTask.Status || tk.Reason != beforeTask.Reason {
		t.Errorf("task = %s: %q, want unchanged %s: %q", tk.Status, tk.Reason, beforeTask.Status, beforeTask.Reason)
	}
	br, err := e.s.GetBranch(ctx, tmsFanIn)
	if err != nil {
		t.Fatal(err)
	}
	if br != before {
		t.Errorf("branch row = %+v, want unchanged %+v", br, before)
	}
	if head := git(t, e.wt, "rev-parse", "HEAD"); head != before.HeadSHA {
		t.Errorf("head = %s, want %s", head, before.HeadSHA)
	}
	if len(e.fake.Calls()) != 0 {
		t.Errorf("runner calls = %v, want none", e.tmsRoles())
	}
}
