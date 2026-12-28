//go:build e2e

package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/testenv"
)

// blockClearE2ERepo makes a repository on main with check_cmd, max_attempts, publish =
// "manual", the fake runner reading script, extraCfg appended to the config, and plan approved
// as g1.
func blockClearE2ERepo(t *testing.T, checkCmd string, maxAttempts int, script, extraCfg, plan string) string {
	t.Helper()
	root := gitRepo(t)
	ctx := context.Background()
	if _, err := gitx.Run(ctx, root, "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	cfg := `check_cmd = ` + strconv.Quote(checkCmd) + `
max_attempts = ` + strconv.Itoa(maxAttempts) + `
publish = "manual"
worktree_root = "` + t.TempDir() + `"
[runner]
kind = "fake"
fake_script = "script.json"
[budget.task]
usd = 0.0
` + extraCfg
	if err := os.WriteFile(project.PathsAt(root).Config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "plan", "--file", writePlan(t, plan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	return root
}

// blockClearE2EStart starts mill with args in root as `mill run` runs for the operator, watching
// after the run, with millisecond scheduler polls, merge checks and keep waits. env adds the
// host environment (Getenv, LookPath, Reach). It returns the run's output, a channel with its
// result and the End of waits for a state the run should reach, closed once the run has returned.
func blockClearE2EStart(t *testing.T, ctx context.Context, root string, env Env, args ...string) (*blockedUpBuffer, <-chan result, testenv.End) {
	t.Helper()
	out, errb := &blockedUpBuffer{}, &blockedUpBuffer{}
	env.Stdout, env.Stderr, env.Dir = out, errb, root
	env.SchedulerPoll, env.TaskRunPoll = groupBPoll, groupBPoll
	env.KeepWait = func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }
	env.MergeWait = func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }
	env.RunWatch = true
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("stdout:\n%s\nstderr:\n%s", out.String(), errb.String())
		}
	})
	done, end := swuGo("mill "+strings.Join(args, " ")+" returned", func() result {
		code := Run(ctx, env, args)
		return result{code: code, stdout: out.String(), stderr: errb.String()}
	})
	return out, done, end
}

// blockClearE2EStop cancels the run started with cancel and waits for its end.
func blockClearE2EStop(t *testing.T, cancel context.CancelFunc, done <-chan result, end testenv.End) result {
	t.Helper()
	cancel()
	return testenv.ReceiveUntil(t, "the run's end after the cancel", done, end)
}

// blockClearE2ETask reads task id.
func blockClearE2ETask(t *testing.T, root, id string) store.Task {
	t.Helper()
	tk, err := openTestStore(t, root).GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

// blockClearE2EWantClear fails the test unless task tk is blocked with the clear condition want.
func blockClearE2EWantClear(t *testing.T, tk store.Task, want store.BlockClear) {
	t.Helper()
	if tk.Status != store.TaskBlocked || tk.BlockClear == nil || *tk.BlockClear != want {
		t.Fatalf("%s = %s, clear %+v (%q); want blocked clearing on %+v", tk.ID, tk.Status, tk.BlockClear, tk.Reason, want)
	}
}

// blockClearE2EStatusEventually waits until task id has status want, failing at once when
// end, the end of the run that should set it, comes first.
func blockClearE2EStatusEventually(t *testing.T, root, id, want string, end testenv.End) {
	t.Helper()
	s := openTestStore(t, root)
	testenv.EventuallyUntil(t, id+" to be "+want, func() bool {
		tk, err := s.GetTask(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		return tk.Status == want
	}, end)
}

// blockClearE2ENoOperatorRetry fails the test when the run's output shows an operator's
// retry request: the block must clear without operator action.
func blockClearE2ENoOperatorRetry(t *testing.T, out string) {
	t.Helper()
	if strings.Contains(out, "Retry requested") {
		t.Errorf("the run saw an operator retry request:\n%s", out)
	}
}

func TestBlockClearE2EFlakyOwnGateIsRetriedOnceItsFixGoalLands(t *testing.T) {
	t.Parallel()
	// g1/a's own first gate failed and passed on its rerun: it is held flaky with fix goal g2.
	e := newFlakyRetryGoal(t)
	blockClearE2EWantClear(t, e.task(t, "g1/a"), store.BlockClear{Kind: store.ClearGoalLands, Ref: "g2"})

	ctx := context.Background()
	fixes, err := e.s.GoalTasks(ctx, "g2")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fixes {
		storetest.SetStatus(t, e.s, f.ID, store.TaskLanded)
	}
	if err := e.s.SetGoalStatus(ctx, "g2", store.GoalLanded, ""); err != nil {
		t.Fatal(err)
	}
	// The retry gates the code again without the implementer; the verifier passes it.
	e.script(t, "", flakyRetryPass, "")

	rctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	_, done, end := blockClearE2EStart(t, rctx, e.root, Env{}, "run", "g1")
	blockClearE2EStatusEventually(t, e.root, "g1/a", store.TaskVerified, end)
	r := blockClearE2EStop(t, cancel, done, end)
	if want := "g1/a: retried (clears when g2 lands)"; !strings.Contains(r.stdout, want) {
		t.Errorf("output lacks %q:\n%s", want, r.stdout)
	}
	blockClearE2ENoOperatorRetry(t, r.stdout)
}

// blockClearE2EParentGate is a check_cmd that passes until the parent's code (w.txt) has
// passed one gate; from then on it fails wherever w.txt is, until the file "fixed" exists in
// dir: the parent's own gate passes, the child's gate and its starting point fail.
func blockClearE2EParentGate(t *testing.T) (cmd, dir string) {
	t.Helper()
	dir = t.TempDir()
	src := `d='` + dir + `'
[ -f "$d/fixed" ] && exit 0
if [ -f w.txt ] && [ -f "$d/parent-gated" ]; then echo "--- FAIL: TestParent (0.00s)"; exit 1; fi
[ -f w.txt ] && touch "$d/parent-gated"
exit 0
`
	script := filepath.Join(dir, "gate.sh")
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return "sh " + script, dir
}

func TestBlockClearE2EChildBlockedByUnlandedParentIsRetriedWhenTheParentLands(t *testing.T) {
	t.Parallel()
	cmd, dir := blockClearE2EParentGate(t)
	script := `{"tasks": {"g1/a": ` + taskSteps(`{"w.txt": "w\n"}`) + `, "g1/b": ` + taskSteps(`{"x.txt": "x\n"}`) + `}}`
	root := blockClearE2ERepo(t, cmd, 1, script, "", rwaChainPlan)
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitNotVerified {
		t.Fatalf("run: %+v", r)
	}
	if tk := blockClearE2ETask(t, root, "g1/a"); tk.Status != store.TaskVerified {
		t.Fatalf("g1/a = %s (%q), want verified", tk.Status, tk.Reason)
	}
	child := blockClearE2ETask(t, root, "g1/b")
	blockClearE2EWantClear(t, child, store.BlockClear{Kind: store.ClearTaskLands, Ref: "g1/a", Free: true})
	if want := "they come from unlanded dependency g1/a, so mill retries this task when g1/a lands"; !strings.Contains(child.Reason, want) {
		t.Fatalf("g1/b's block does not name its parent: %q lacks %q", child.Reason, want)
	}

	// The parent lands on main with what failed fixed.
	s := openTestStore(t, root)
	br, err := s.GetBranch(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	gitC(t, root, "merge", "-q", "--no-edit", br.Name)
	if err := os.WriteFile(filepath.Join(dir, "fixed"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, "g1/a", store.TaskLanded)

	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	_, done, end := blockClearE2EStart(t, ctx, root, Env{}, "run", "g1")
	blockClearE2EStatusEventually(t, root, "g1/b", store.TaskVerified, end)
	r := blockClearE2EStop(t, cancel, done, end)
	if want := "g1/b: retried (clears when g1/a lands)"; !strings.Contains(r.stdout, want) {
		t.Errorf("output lacks %q:\n%s", want, r.stdout)
	}
	blockClearE2ENoOperatorRetry(t, r.stdout)
}

func TestBlockClearE2EHostFailureHoldsStartsAndResumesWithoutAnAttempt(t *testing.T) {
	t.Parallel()
	// The first implementer run fails on the host; the second does the work. With
	// max_attempts 1 the task verifies only when the failure costs no attempt.
	script := `{"tasks": {"g1/a": {
  "implementer": [{"error": "herdr host: server unreachable"},
                  {"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"w.txt": "w\n"}}],
  "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}}}`
	root := blockClearE2ERepo(t, "true", 1, script, "[host]\nkind = \"herdr\"\nkeep_failed = \"0s\"\n", rwPlan)
	lookPath, log := fakeHerdr(t)
	bin := filepath.Join(filepath.Dir(log), "herdr")
	env := Env{Getenv: fakeGetenv(map[string]string{"HERDR_ENV": "1", "HERDR_WORKSPACE_ID": "w8"}), LookPath: lookPath}
	// With its program gone, herdr does not answer the host check.
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	out, done, end := blockClearE2EStart(t, ctx, root, env, "run", "g1")
	var needsOut string
	testenv.EventuallyUntil(t, "mill needs to show the host hold", func() bool {
		needsOut = needsClearText(t, root)
		return strings.Contains(needsOut, "host — host does not work:") && strings.Contains(needsOut, "task starts held since")
	}, end)
	if tk := blockClearE2ETask(t, root, "g1/a"); tk.Status == store.TaskVerified || tk.Status == store.TaskRunning {
		t.Fatalf("g1/a = %s while the host is held, want it held", tk.Status)
	}
	if o := out.String(); strings.Contains(o, "g1/a: back to pending") || strings.Contains(o, "g1/a: retried") {
		t.Fatalf("g1/a resumed while the host does not work:\n%s", o)
	}

	testenv.WriteExecutable(t, bin, tuiHerdr)
	blockClearE2EStatusEventually(t, root, "g1/a", store.TaskVerified, end)
	r := blockClearE2EStop(t, cancel, done, end)
	// The scheduler's host check or a keeper pass, whichever sees the host work first, sets
	// it back to pending.
	if !strings.Contains(r.stdout, "g1/a: back to pending (host works again)") &&
		!strings.Contains(r.stdout, "g1/a: retried (clears when the host works again)") {
		t.Errorf("output lacks g1/a resuming once the host works:\n%s", r.stdout)
	}
	if !strings.Contains(r.stdout, "g1/a: verified at") || !strings.Contains(r.stdout, "(1 attempt(s) this run;") {
		t.Errorf("g1/a did not verify on its one counted attempt:\n%s", r.stdout)
	}
	if n := rebaseResolveRoles(t, openTestStore(t, root), "g1/a"); n["verifier"] != 1 {
		t.Errorf("attempts by role = %v, want one verifier", n)
	}
	if strings.Contains(needsClearText(t, root), "host — host does not work") {
		t.Errorf("mill needs still shows the host hold after the host works")
	}
}

func TestBlockClearE2EUnreachablePublishIsRetriedWithItsApprovalOnceReachable(t *testing.T) {
	t.Parallel()
	root, bare, s := rpbSolo(t)
	if tk := rpbTask(t, s, "solo"); !tk.Approved {
		t.Fatalf("solo is not approved before the publish: %+v", tk)
	}
	// Nothing listens on this port: git fails with "Connection refused". The publish the
	// operator retries meets it.
	gitC(t, root, "remote", "set-url", "origin", "git://127.0.0.1:1/none.git")
	// A standalone task has no run to hand its retry to: task retry refuses it.
	if r := run(t, root, nil, "task", "retry", "solo"); r.code == ExitOK || !strings.Contains(r.stderr, "mill task rebase solo") {
		t.Fatalf("task retry of a standalone publish-blocked task: %+v; want it refused naming `mill task rebase solo`", r)
	}
	// The publish a run retries (republishBlocked) meets the unreachable remote.
	paths, cfg, ps, err := openProject(context.Background(), Env{Dir: root})
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	renv := Env{Dir: root, Stdout: io.Discard, Stderr: io.Discard}
	rv, err := newMoveResolver(renv, "run", paths, cfg, ps, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := republishBlocked(context.Background(), renv, ps, cfg, paths, store.NewClaimer("run"), rv, rpbTask(t, s, "solo")); err == nil {
		t.Fatal("the retried publish succeeded with the remote unreachable")
	}
	tk := rpbTask(t, s, "solo")
	blockClearE2EWantClear(t, tk, store.BlockClear{Kind: store.ClearReachable, Free: true})
	if !tk.Approved || tk.PublishBlocked == 0 {
		t.Fatalf("solo = approved %v, publish-blocked mark %d; want approved and publish-blocked", tk.Approved, tk.PublishBlocked)
	}

	// The run's reachability probe fails until the remote is back.
	reachable := make(chan struct{})
	reach := func(ctx context.Context) error {
		select {
		case <-reachable:
			return nil
		default:
			return errUnreachableForTest
		}
	}
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	out, done, end := blockClearE2EStart(t, ctx, root, Env{Reach: reach}, "run")
	testenv.EventuallyUntil(t, "a keeper pass to leave solo blocked while unreachable", func() bool {
		return strings.Contains(out.String(), "solo: stays blocked (")
	}, end)
	if tk := rpbTask(t, s, "solo"); tk.Status != store.TaskBlocked {
		t.Fatalf("solo = %s while the remote is unreachable, want blocked", tk.Status)
	}

	gitC(t, root, "remote", "set-url", "origin", bare)
	close(reachable)
	// Retried, it is verified again and still approved, queued to publish (publish = "manual").
	blockClearE2EStatusEventually(t, root, "solo", store.TaskVerified, end)
	r := blockClearE2EStop(t, cancel, done, end)
	tk = rpbTask(t, s, "solo")
	if !tk.Approved || tk.PublishBlocked != 0 || tk.BlockClear != nil {
		t.Errorf("solo = %s, approved %v, mark %d, clear %+v; want verified with its approval kept", tk.Status, tk.Approved, tk.PublishBlocked, tk.BlockClear)
	}
	if want := "solo: retried (clears when the API and origin are reachable)"; !strings.Contains(r.stdout, want) {
		t.Errorf("output lacks %q:\n%s", want, r.stdout)
	}
	blockClearE2ENoOperatorRetry(t, r.stdout)
}

// errUnreachableForTest is the failure of the injected reachability probe.
var errUnreachableForTest = errors.New("dial 127.0.0.1:1: connection refused")
