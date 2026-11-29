package keeper

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// ciGateEnv is a ciFixEnv whose gate logs every run to a marker file.
type ciGateEnv struct {
	*ciFixEnv
	marker string
}

// ciGateSetup publishes g1/a with a status hook (ciFixSetup) and a gate that appends a line
// to a marker file on every run and passes when check does. restackGate sets restack_gate.
func ciGateSetup(t *testing.T, check string, script runner.Script, restackGate string, ciFix bool) *ciGateEnv {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "gate-runs")
	e := &ciGateEnv{ciFixEnv: ciFixSetup(t, "echo run >> '"+marker+"' && "+check, script, ciFix), marker: marker}
	e.o.Cfg.RestackGate = restackGate
	e.o.Pipeline.Cfg = e.o.Cfg
	e.ciFixScript(t, "pending")
	return e
}

// ciGateRuns counts the gate command's runs.
func (e *ciGateEnv) ciGateRuns(t *testing.T) int {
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

// ciGateDeferred lists the heads named by the task's gate-deferred-to-ci events.
func (e *ciGateEnv) ciGateDeferred(t *testing.T) []string {
	t.Helper()
	evs, err := e.o.Store.TaskEvents(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	var heads []string
	for _, ev := range evs {
		if ev.Kind != GateDeferredToCIEvent {
			continue
		}
		var d map[string]string
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		heads = append(heads, d["head"])
	}
	return heads
}

// ciGateBranch is the branch row of g1/a.
func (e *ciGateEnv) ciGateBranch(t *testing.T) store.Branch {
	t.Helper()
	br, err := e.o.Store.GetBranch(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	return br
}

// ciGateRestackByRerere moves main so that g1/a conflicts with it and teaches rerere the
// resolution, so the keeper restacks it without the resolver. It returns main's new tip.
func (e *ciGateEnv) ciGateRestackByRerere(t *testing.T) string {
	t.Helper()
	tip := e.moveMain(t, "shared.txt", mainSide)
	e.recordResolution(t, tip)
	return tip
}

// ciGateAssertGatedLocally checks the pass restacked, gated and re-published g1/a at its new
// head with no gate-deferred-to-ci event.
func (e *ciGateEnv) ciGateAssertGatedLocally(t *testing.T, res Result, old string) {
	t.Helper()
	if len(res.Rebased) != 1 || len(res.Republished) != 1 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if n := e.ciGateRuns(t); n != 1 {
		t.Fatalf("gate runs = %d, want 1\n%s", n, e.out)
	}
	br := e.ciGateBranch(t)
	head := git(t, e.wt, "rev-parse", "HEAD")
	if br.HeadSHA != head || br.GateSHA != head || head == e.head {
		t.Fatalf("branch = %+v, worktree head %s; want gated at the restacked head", br, head)
	}
	if remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID)); remote == old || remote != br.PublishedSHA {
		t.Fatalf("review branch = %s, old %s, recorded %s", remote, old, br.PublishedSHA)
	}
	if d := e.ciGateDeferred(t); len(d) != 0 {
		t.Fatalf("gate-deferred-to-ci events name %v, want none", d)
	}
}

func TestCIGateRestackedPublishedTaskIsRepublishedWithoutLocalGate(t *testing.T) {
	t.Parallel()
	e := ciGateSetup(t, "true", runner.Script{}, "ci", false)
	old := e.ciFixPublished(t)
	tip := e.ciGateRestackByRerere(t)

	res := e.pass(t)
	if len(res.Rebased) != 1 || len(res.Republished) != 1 || len(res.Blocked) != 0 || len(res.Fixed) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if n := e.ciGateRuns(t); n != 0 || e.keeperGates(t) != 0 {
		t.Fatalf("gate runs = %d, keeper gate events = %d; want the gate deferred to CI\n%s", n, e.keeperGates(t), e.out)
	}
	br := e.ciGateBranch(t)
	head := git(t, e.wt, "rev-parse", "HEAD")
	if br.HeadSHA != head || head == e.head || br.StartSHA != tip {
		t.Fatalf("branch = %+v, worktree head %s; want restacked onto %s", br, head, tip)
	}
	if br.GateSHA == head {
		t.Fatalf("gate_sha = %s: recorded for a head the gate never ran on", br.GateSHA)
	}
	if d := e.ciGateDeferred(t); len(d) != 1 || d[0] != head {
		t.Fatalf("gate-deferred-to-ci events name %v, want [%s]", d, head)
	}
	remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID))
	if remote == old || remote != br.PublishedSHA || remote != res.Republished[0].SHA {
		t.Fatalf("review branch = %s, old %s, recorded %s", remote, old, br.PublishedSHA)
	}
	if git(t, e.root, "rev-parse", remote+"^") != tip {
		t.Fatalf("republished commit is not on %s", tip)
	}
	if msg := git(t, e.bare, "log", "-1", "--format=%B", remote); !strings.Contains(msg, "Gate: deferred to CI at "+short(head)) {
		t.Fatalf("published message does not say the gate is deferred:\n%s", msg)
	}
	if !strings.Contains(e.out.String(), taskID+": gate deferred to CI at "+short(head)) {
		t.Fatalf("output does not show the deferral:\n%s", e.out)
	}
	// The status hook is the check: it is asked about the new published head.
	if q := e.ciFixQueried(t); len(q) != 1 || q[0] != remote {
		t.Fatalf("status hook queried %v, want %s", q, remote)
	}
	if tk := ciFixStatus(t, e.ciFixEnv); tk.Status != store.TaskPublished {
		t.Fatalf("status = %s (%s), want published", tk.Status, tk.Reason)
	}
}

func TestCIGateFailureOfDeferredHeadStartsFixerWhenCIFixIsOn(t *testing.T) {
	t.Parallel()
	e := ciGateSetup(t, "true", runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"shared.txt": resolved + "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	}, "ci", true)
	e.ciGateRestackByRerere(t)
	e.ciFixScript(t, "failure", ciFixChecks...)

	res := e.pass(t)
	if len(res.Rebased) != 1 || len(res.CI) != 1 || res.CI[0].State != "failure" {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	deferred := e.ciGateDeferred(t)
	if len(deferred) != 1 || res.Rebased[0].NewHead != deferred[0] {
		t.Fatalf("gate-deferred-to-ci events name %v, rebased %+v", deferred, res.Rebased)
	}
	ip := e.ciFixImplPrompts()
	if len(ip) != 1 || !strings.Contains(ip[0], "[ci] CI check `unit` failed") {
		t.Fatalf("implementer prompts = %q, want one fixer run on the CI failure\n%s", ip, e.out)
	}
	if len(res.Fixed) != 1 || res.Fixed[0] != taskID || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if tk := ciFixStatus(t, e.ciFixEnv); tk.Status != store.TaskPublished {
		t.Fatalf("status = %s (%s), want published", tk.Status, tk.Reason)
	}
}

func TestCIGateFailureOfDeferredHeadIsShownWhenCIFixIsOff(t *testing.T) {
	t.Parallel()
	e := ciGateSetup(t, "true", runner.Script{}, "ci", false)
	e.ciGateRestackByRerere(t)
	e.ciFixScript(t, "failure", ciFixChecks...)

	res := e.pass(t)
	if len(res.Republished) != 1 || len(res.CI) != 1 || res.CI[0].State != "failure" || res.CI[0].SHA != e.ciFixPublished(t) {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if !strings.Contains(e.out.String(), taskID+": CI failure at "+short(e.ciFixPublished(t))+": unit, e2e") {
		t.Fatalf("output does not show the failure:\n%s", e.out)
	}
	if n := len(e.fake.Calls()); n != 0 || len(res.Fixed) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("agent calls = %d, result = %+v; want no fixer", n, res)
	}
}

func TestCIGateRestackResolvedByAgentStillRunsGateAndVerifier(t *testing.T) {
	t.Parallel()
	e := ciGateSetup(t, "grep -q 'main task' shared.txt", runner.Script{
		runner.RoleResolver: {resolverStep(map[string]string{"shared.txt": resolved})},
		runner.RoleVerifier: {verdictStep("pass")},
	}, "ci", false)
	old := e.ciFixPublished(t)
	e.moveMain(t, "shared.txt", mainSide)

	res := e.pass(t)
	if len(res.ResolvedAgent) != 1 {
		t.Fatalf("result = %+v, want resolved by the agent\n%s", res, e.out)
	}
	e.ciGateAssertGatedLocally(t, res, old)
	if n := e.roleCalls(runner.RoleVerifier); n != 1 {
		t.Fatalf("verifier runs = %d, want 1", n)
	}
}

func TestCIGateWithoutStatusHookRunsLocalGate(t *testing.T) {
	t.Parallel()
	e := ciGateSetup(t, "true", runner.Script{}, "ci", false)
	e.o.Cfg.Status = ""
	old := e.ciFixPublished(t)
	e.ciGateRestackByRerere(t)

	e.ciGateAssertGatedLocally(t, e.pass(t), old)
}

func TestRestackGateLocalRunsGateAsBefore(t *testing.T) {
	t.Parallel()
	for _, gate := range []string{"", "local"} {
		t.Run("restack_gate="+gate, func(t *testing.T) {
			t.Parallel()
			e := ciGateSetup(t, "true", runner.Script{}, gate, false)
			old := e.ciFixPublished(t)
			e.ciGateRestackByRerere(t)

			e.ciGateAssertGatedLocally(t, e.pass(t), old)
		})
	}
}

func TestCIGateUnpublishedTaskKeepsLocalGate(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "gate-runs")
	e := &ciGateEnv{ciFixEnv: &ciFixEnv{env: setup(t, "echo run >> '"+marker+"'", runner.Script{})}, marker: marker}
	e.o.Cfg.RestackGate = "ci"
	e.o.Cfg.Status = "exit 4"
	e.ciGateRestackByRerere(t)

	res := e.pass(t)
	if len(res.Rebased) != 1 || len(res.Republished) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	head := git(t, e.wt, "rev-parse", "HEAD")
	if n := e.ciGateRuns(t); n != 1 || e.ciGateBranch(t).GateSHA != head {
		t.Fatalf("gate runs = %d, branch = %+v; want gated at %s", n, e.ciGateBranch(t), head)
	}
	if d := e.ciGateDeferred(t); len(d) != 0 {
		t.Fatalf("gate-deferred-to-ci events name %v, want none", d)
	}
}

func TestCIGateReusesPassedGateOfIdenticalTree(t *testing.T) {
	t.Parallel()
	e := ciGateSetup(t, "true", runner.Script{}, "ci", false)
	// Gate the tree the restack will produce, from another branch, so it is recorded as passed.
	tip := e.ciGateRestackByRerere(t)
	ctx := context.Background()
	other := filepath.Join(t.TempDir(), "other")
	git(t, e.root, "worktree", "add", "-q", "-b", "other", other, tip)
	writeCommit(t, other, "shared.txt", resolved, "same tree")
	if _, err := publish.GateAtHead(ctx, publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID},
		ciFixStatus(t, e.ciFixEnv), store.Branch{TaskID: taskID, Name: "other", Worktree: other}, "test"); err != nil {
		t.Fatal(err)
	}
	if n := e.ciGateRuns(t); n != 1 {
		t.Fatalf("gate runs = %d, want 1 before the pass", n)
	}

	res := e.pass(t)
	if len(res.Republished) != 1 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	head := git(t, e.wt, "rev-parse", "HEAD")
	if n := e.ciGateRuns(t); n != 1 || e.ciGateBranch(t).GateSHA != head {
		t.Fatalf("gate runs = %d, branch = %+v; want the passed gate reused at %s\n%s", n, e.ciGateBranch(t), head, e.out)
	}
	if d := e.ciGateDeferred(t); len(d) != 0 {
		t.Fatalf("gate-deferred-to-ci events name %v, want none (the gate was reused)", d)
	}
}
