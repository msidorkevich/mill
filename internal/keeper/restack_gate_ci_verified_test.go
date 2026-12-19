package keeper

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// rcv2Env is a ksmEnv whose parent g1/a is published and merged into main, with its child
// g1/c verified and approved but not published, and a gate that logs every run to marker.
type rcv2Env struct {
	*ksmEnv
	marker string
}

// rcv2Setup publishes g1/a, approves g1/c, merges g1/a's review into main and moves main on,
// so that the next pass lands g1/a and moves g1/c onto main. With conflict, main's move adds
// a c.txt of its own, so that g1/c conflicts with it. restackGate sets restack_gate; a status
// hook reporting pending CI is set.
func rcv2Setup(t *testing.T, restackGate string, conflict bool, script runner.Script) *rcv2Env {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "gate-runs")
	e := ksmSetup(t)
	e.o.Cfg.CheckCmd = "echo run >> '" + marker + "'"
	e.o.Pipeline.Runner = runner.NewFake(script)
	e.fake = e.o.Pipeline.Runner.(*runner.Fake)
	e.o.Claimer = store.NewClaimer("keep")
	ctx := context.Background()
	aid, err := e.o.Store.StartAttempt(ctx, ksmChild, 1, "implementer")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.o.Store.FinishAttempt(ctx, aid, "ok", budget.Usage{}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.o.Store.ApproveTask(ctx, ksmChild, 1); err != nil {
		t.Fatal(err)
	}
	e.ksmPublish(t, taskID)
	status, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: "pending", URL: "https://example.test/pr/1", Checks: []hook.StatusCheck{}})
	if err != nil {
		t.Fatal(err)
	}
	statusFile := filepath.Join(t.TempDir(), "status.json")
	if err := os.WriteFile(statusFile, append(status, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	e.o.Cfg.OnUpdate = "echo https://example.test/pr/1"
	// It answers pr-state with an open pull request and the CI status with pending.
	e.o.Cfg.Status = `in=$(cat); case "$in" in *'"pr-state"'*) echo '{"schema":"mill/pr-state@1","state":"open","number":1,"target":"main","url":"https://example.test/pr/1"}';; *'"pr-comments"'*) exit 64;; *) cat '` + statusFile + `';; esac`
	e.o.Cfg.RestackGate = restackGate
	e.o.Pipeline.Cfg = e.o.Cfg
	e.ksmMerge(t, publish.ReviewRef(taskID), "main")
	git(t, e.forge, "checkout", "-q", "-B", "main", "origin/main")
	if conflict {
		writeCommit(t, e.forge, "c.txt", "main's own c\n", "main adds c.txt")
	} else {
		writeCommit(t, e.forge, "other.txt", "main moves on\n", "main moves on")
	}
	git(t, e.forge, "push", "-q", "origin", "main")
	return &rcv2Env{ksmEnv: e, marker: marker}
}

// rcv2TeachRerere teaches rerere how to resolve g1/c's conflict with the new main, then puts
// the child's branch back.
func (e *rcv2Env) rcv2TeachRerere(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	br := lmcBranch(t, e.o.Store, ksmChild)
	git(t, e.root, "fetch", "-q", "origin")
	tip := git(t, e.root, "rev-parse", "origin/main")
	st, err := gitx.RebaseStart(ctx, br.Worktree, tip, br.StartSHA, true)
	if err != nil || st.Done {
		t.Fatalf("rebase = %+v, %v; want a stop", st, err)
	}
	if err := os.WriteFile(filepath.Join(br.Worktree, "c.txt"), []byte("main's own c\nchild\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if st, err = gitx.RebaseContinue(ctx, br.Worktree, st.Files, true); err != nil || !st.Done {
		t.Fatalf("continue = %+v, %v", st, err)
	}
	git(t, br.Worktree, "reset", "-q", "--hard", br.HeadSHA)
}

// rcv2GateRuns counts the gate command's runs.
func (e *rcv2Env) rcv2GateRuns(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(e.marker)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "run\n")
}

// rcv2Deferred counts g1/c's gate-deferred-to-ci events.
func (e *rcv2Env) rcv2Deferred(t *testing.T) int {
	t.Helper()
	return lcpEvents(t, e.o.Store, ksmChild, GateDeferredToCIEvent, 0)
}

// rcv2Remote is g1/c's review branch on the remote, "" when there is none.
func (e *rcv2Env) rcv2Remote(t *testing.T) string {
	t.Helper()
	sha, err := gitx.RevParse(context.Background(), e.bare, "refs/heads/"+publish.ReviewRef(ksmChild))
	if err != nil {
		return ""
	}
	return sha
}

// rcv2AssertMoved checks the parent landed and g1/c moved onto main.
func (e *rcv2Env) rcv2AssertMoved(t *testing.T, before store.Branch) store.Branch {
	t.Helper()
	if tk := mergeRecheckStatus(t, e.o.Store, taskID); tk.Status != store.TaskLanded {
		t.Fatalf("%s is %s, want landed\n%s", taskID, tk.Status, e.out)
	}
	br := lmcBranch(t, e.o.Store, ksmChild)
	if br.Base != "main" || br.HeadSHA == before.HeadSHA {
		t.Fatalf("g1/c branch = %+v, before %+v; want moved onto main\n%s", br, before, e.out)
	}
	return br
}

// rcv2AssertPushed checks g1/c is published at its moved head.
func (e *rcv2Env) rcv2AssertPushed(t *testing.T, br store.Branch) {
	t.Helper()
	if tk := mergeRecheckStatus(t, e.o.Store, ksmChild); !store.IsPublished(tk.Status) {
		t.Fatalf("g1/c is %s (%s), want published\n%s", tk.Status, tk.Reason, e.out)
	}
	remote := e.rcv2Remote(t)
	if remote == "" || remote != br.PublishedSHA {
		t.Fatalf("g1/c review branch = %q, recorded %s\n%s", remote, br.PublishedSHA, e.out)
	}
	if git(t, e.root, "rev-parse", remote+"^") != git(t, e.root, "rev-parse", "origin/main") {
		t.Fatalf("published commit %s is not on main\n%s", remote, e.out)
	}
}

func TestRestackGateCIPushesCleanlyMovedVerifiedTaskWithoutLocalGate(t *testing.T) {
	t.Parallel()
	e := rcv2Setup(t, "ci", false, runner.Script{})
	before := lmcBranch(t, e.o.Store, ksmChild)

	res := e.pass(t)
	br := e.rcv2AssertMoved(t, before)
	e.rcv2AssertPushed(t, br)
	if n := e.rcv2GateRuns(t); n != 0 {
		t.Fatalf("gate runs = %d, want none (CI checks)\n%s", n, e.out)
	}
	if n := e.rcv2Deferred(t); n != 1 {
		t.Fatalf("gate-deferred-to-ci events = %d, want 1\n%s", n, e.out)
	}
	if br.GateSHA == br.HeadSHA {
		t.Fatalf("gate_sha = %s: recorded for a head the gate never ran on", br.GateSHA)
	}
	if !strings.Contains(e.out.String(), ksmChild+": gate deferred to CI at "+short(br.HeadSHA)) {
		t.Fatalf("output does not show the deferral:\n%s", e.out)
	}
	if len(res.Blocked) != 0 || len(res.Sync.Blocked) != 0 || len(res.Queued) != 0 {
		t.Fatalf("blocked %+v, sync blocked %+v, queued %+v\n%s", res.Blocked, res.Sync.Blocked, res.Queued, e.out)
	}
}

func TestRestackGateCICleanVerifiedMoveTakesNoGateSlot(t *testing.T) {
	t.Parallel()
	e := rcv2Setup(t, "ci", false, runner.Script{})
	e.o.MaxParallelGates, e.o.GateSlotPoll = 1, gateSlotPipelinePoll
	before := lmcBranch(t, e.o.Store, ksmChild)
	// Every gate slot is held for the whole pass: a gate would wait for one forever.
	release := gateSlotPipelineHold(t, e.o.Store)
	defer release()
	type passResult struct {
		res Result
		err error
	}
	done := make(chan passResult, 1)
	go func() {
		res, err := Pass(context.Background(), e.o)
		done <- passResult{res, err}
	}()
	r := testenv.Receive(t, "the pass to end while every gate slot is held", done)
	if r.err != nil {
		t.Fatalf("Pass: %v\n%s", r.err, e.out)
	}
	e.rcv2AssertPushed(t, e.rcv2AssertMoved(t, before))
	if n := e.rcv2GateRuns(t); n != 0 {
		t.Fatalf("gate runs = %d, want none\n%s", n, e.out)
	}
}

func TestRestackGateCIGatesVerifiedTaskMovedByRerereBeforePushing(t *testing.T) {
	t.Parallel()
	e := rcv2Setup(t, "ci", true, runner.Script{})
	e.rcv2TeachRerere(t)
	before := lmcBranch(t, e.o.Store, ksmChild)

	res := e.pass(t)
	if len(res.ResolvedRerere) != 1 || res.ResolvedRerere[0] != ksmChild {
		t.Fatalf("resolved by rerere = %v, want [%s]\n%s", res.ResolvedRerere, ksmChild, e.out)
	}
	br := e.rcv2AssertMoved(t, before)
	if n := e.rcv2GateRuns(t); n != 1 || br.GateSHA != br.HeadSHA {
		t.Fatalf("gate runs = %d, branch = %+v; want gated once at the moved head\n%s", n, br, e.out)
	}
	e.rcv2AssertPushed(t, br)
	if n := e.rcv2Deferred(t); n != 0 {
		t.Fatalf("gate-deferred-to-ci events = %d, want none\n%s", n, e.out)
	}
}

func TestRestackGateCIGatesVerifiedTaskResolvedByAgentBeforePushing(t *testing.T) {
	t.Parallel()
	e := rcv2Setup(t, "ci", true, runner.Script{
		runner.RoleResolver: {resolverStep(map[string]string{"c.txt": "main's own c\nchild\n"})},
		runner.RoleVerifier: {verdictStep("pass")},
	})
	before := lmcBranch(t, e.o.Store, ksmChild)

	res := e.pass(t)
	if len(res.ResolvedAgent) != 1 || res.ResolvedAgent[0] != ksmChild {
		t.Fatalf("resolved by the agent = %v, want [%s]\n%s", res.ResolvedAgent, ksmChild, e.out)
	}
	br := e.rcv2AssertMoved(t, before)
	if n := e.rcv2GateRuns(t); n != 1 || br.GateSHA != br.HeadSHA {
		t.Fatalf("gate runs = %d, branch = %+v; want gated once at the moved head\n%s", n, br, e.out)
	}
	if n := e.roleCalls(runner.RoleVerifier); n != 1 {
		t.Fatalf("verifier runs = %d, want 1", n)
	}
	e.rcv2AssertPushed(t, br)
	if n := e.rcv2Deferred(t); n != 0 {
		t.Fatalf("gate-deferred-to-ci events = %d, want none\n%s", n, e.out)
	}
}

func TestRestackGateCIOffGatesVerifiedTaskAsBefore(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, gate string }{{"local", "local"}, {"ci-without-status-hook", "ci"}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := rcv2Setup(t, tc.gate, false, runner.Script{})
			if tc.name == "ci-without-status-hook" {
				e.o.Cfg.Status = ""
				e.o.Pipeline.Cfg = e.o.Cfg
			}
			before := lmcBranch(t, e.o.Store, ksmChild)

			res := e.pass(t)
			br := e.rcv2AssertMoved(t, before)
			if n := e.rcv2GateRuns(t); n != 1 || br.GateSHA != br.HeadSHA {
				t.Fatalf("gate runs = %d, branch = %+v; want gated once at the moved head\n%s", n, br, e.out)
			}
			if n := e.rcv2Deferred(t); n != 0 {
				t.Fatalf("gate-deferred-to-ci events = %d, want none\n%s", n, e.out)
			}
			// The move does not push it: the approval queue publishes it at its gated head.
			if remote := e.rcv2Remote(t); remote != "" && remote != lmcBranch(t, e.o.Store, ksmChild).PublishedSHA {
				t.Fatalf("g1/c review branch at %s, recorded %+v\n%s", remote, lmcBranch(t, e.o.Store, ksmChild), e.out)
			}
			if !strings.Contains(e.out.String(), ksmChild+": published from the queue") {
				t.Fatalf("g1/c not left to the approval queue:\n%s", e.out)
			}
			if len(res.Blocked) != 0 || len(res.Sync.Blocked) != 0 {
				t.Fatalf("blocked %+v, sync blocked %+v\n%s", res.Blocked, res.Sync.Blocked, e.out)
			}
		})
	}
}
