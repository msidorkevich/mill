package keeper

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// fixerReturnRunner wraps the fake runner and calls onFixer once, when the fixer's
// implementer attempt runs, before the fake answers.
type fixerReturnRunner struct {
	runner.Runner
	once    sync.Once
	onFixer func(ctx context.Context)
}

func (r *fixerReturnRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	if req.Role == runner.RoleImplementer {
		r.once.Do(func() { r.onFixer(ctx) })
	}
	return r.Runner.Run(ctx, req)
}

// fixerReturnState is what a test sees of g1/a at one moment.
type fixerReturnState struct {
	status, returnStatus, publishedSHA string
	approved                           bool
}

func fixerReturnRead(t *testing.T, e *env) fixerReturnState {
	t.Helper()
	ctx := context.Background()
	tk, err := e.o.Store.GetTask(ctx, taskID)
	if err != nil {
		t.Error(err)
		return fixerReturnState{}
	}
	br, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Error(err)
		return fixerReturnState{}
	}
	return fixerReturnState{tk.Status, tk.ReturnStatus, br.PublishedSHA, tk.Approved}
}

// fixerReturnSetup is setup with g1/a approved and, when publish is set, published; main moved
// so that its restack (rerere resolves it) turns the gate red and the keeper's fixer runs.
func fixerReturnSetup(t *testing.T, publishIt bool) *env {
	t.Helper()
	e := setup(t, "grep -q fixed shared.txt", runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"shared.txt": resolved + "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	})
	ctx := context.Background()
	if err := e.o.Store.ApproveTask(ctx, taskID, 1); err != nil {
		t.Fatal(err)
	}
	if publishIt {
		if _, err := publish.Publish(ctx, publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID}); err != nil {
			t.Fatal(err)
		}
	}
	e.recordResolution(t, e.moveMain(t, "shared.txt", mainSide))
	e.o.Claimer = store.NewClaimer("keep")
	return e
}

// fixerReturnKill makes the fixer's implementer attempt simulate the kill of the keeper: its
// claim is released, as a dead process's claim is, and RecoverInterrupted runs while the task
// is still running. It returns where the state after recovery is recorded.
func fixerReturnKill(t *testing.T, e *env) *fixerReturnState {
	t.Helper()
	var before, after fixerReturnState
	e.o.Pipeline.Runner = &fixerReturnRunner{Runner: e.fake, onFixer: func(ctx context.Context) {
		before = fixerReturnRead(t, e)
		if before.status != store.TaskRunning {
			t.Errorf("status while the fixer runs = %s, want running", before.status)
		}
		if err := e.o.Store.ReleaseClaims(ctx, e.o.Claimer, []string{taskID}); err != nil {
			t.Error(err)
			return
		}
		if n, _, err := e.o.Store.RecoverInterrupted(ctx, nil); err != nil || n != 1 {
			t.Errorf("RecoverInterrupted = %d, %v; want 1 task recovered", n, err)
		}
		after = fixerReturnRead(t, e)
	}}
	return &after
}

func TestFixerRecordsReturnStatus(t *testing.T) {
	t.Parallel()
	e := fixerReturnSetup(t, true)
	var during fixerReturnState
	e.o.Pipeline.Runner = &fixerReturnRunner{Runner: e.fake, onFixer: func(context.Context) { during = fixerReturnRead(t, e) }}

	res := e.pass(t)
	if len(res.Fixed) != 1 || res.Fixed[0] != taskID {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if during.status != store.TaskRunning || during.returnStatus != store.TaskPublished {
		t.Errorf("while the fixer runs: %+v; want running with return_status published", during)
	}
	if got := fixerReturnRead(t, e); got.status != store.TaskPublished || got.returnStatus != "" {
		t.Errorf("after the fixer: %+v; want published with no return_status", got)
	}
}

func TestFixerReturnStatusIsClearedWhenTheFixerFails(t *testing.T) {
	t.Parallel()
	e := fixApproveSetup(t, "grep -q fixed shared.txt", runner.Script{
		runner.RoleImplementer: {implStep(nil), implStep(nil), implStep(nil), implStep(nil), implStep(nil)},
		runner.RoleVerifier:    {verdictStep("pass")},
	})
	var during fixerReturnState
	e.o.Pipeline.Runner = &fixerReturnRunner{Runner: e.fake, onFixer: func(context.Context) { during = fixerReturnRead(t, e) }}

	res := e.pass(t)
	if len(res.Fixed) != 0 || len(res.Blocked) == 0 {
		t.Fatalf("result = %+v; want the fixer to fail\n%s", res, e.out)
	}
	if during.status != store.TaskRunning || during.returnStatus != store.TaskVerified || !during.approved {
		t.Errorf("while the fixer runs: %+v; want running, approved, with return_status verified", during)
	}
	got := fixerReturnRead(t, e)
	if got.status == store.TaskRunning || got.returnStatus != "" || got.approved {
		t.Errorf("after the failed fixer: %+v; want it ended without return_status or approval", got)
	}
}

func TestRecoverInterruptedRestoresFixerReturnStatusOfPublishedTask(t *testing.T) {
	t.Parallel()
	e := fixerReturnSetup(t, true)
	published := fixerReturnRead(t, e).publishedSHA
	after := fixerReturnKill(t, e)

	Pass(context.Background(), e.o) // the run after the simulated kill is not what is checked
	want := fixerReturnState{status: store.TaskPublished, publishedSHA: published, approved: true}
	if published == "" || *after != want {
		t.Errorf("after recovery: %+v; want %+v\n%s", *after, want, e.out)
	}
}

func TestRecoverInterruptedRestoresFixerReturnStatusOfVerifiedTask(t *testing.T) {
	t.Parallel()
	e := fixerReturnSetup(t, false)
	after := fixerReturnKill(t, e)

	Pass(context.Background(), e.o) // the run after the simulated kill is not what is checked
	want := fixerReturnState{status: store.TaskVerified, approved: true}
	if *after != want {
		t.Errorf("after recovery: %+v; want %+v\n%s", *after, want, e.out)
	}
}

func TestCIFixerRecordsReturnStatusAndRecoveryRestoresIt(t *testing.T) {
	t.Parallel()
	e := fixerReturnCISetup(t)
	e.ciFixScript(t, "failure", ciFixChecks...)
	e.o.Claimer = store.NewClaimer("keep")
	published := e.ciFixPublished(t)
	if !fixerReturnRead(t, e.env).approved {
		t.Fatal("g1/a is not approved before the CI fixer runs")
	}
	var during fixerReturnState
	after := fixerReturnKill(t, e.env)
	kill := e.o.Pipeline.Runner.(*fixerReturnRunner).onFixer
	e.o.Pipeline.Runner.(*fixerReturnRunner).onFixer = func(ctx context.Context) {
		during = fixerReturnRead(t, e.env)
		kill(ctx)
	}

	Pass(context.Background(), e.o) // the run after the simulated kill is not what is checked
	if during.status != store.TaskRunning || during.returnStatus != store.TaskPublished {
		t.Errorf("while the CI fixer runs: %+v; want running with return_status published", during)
	}
	want := fixerReturnState{status: store.TaskPublished, publishedSHA: published, approved: true}
	if published == "" || *after != want {
		t.Errorf("after recovery: %+v; want %+v\n%s", *after, want, e.out)
	}
}

// fixerReturnCISetup is ciFixSetup with g1/a approved before it is published (a published task
// cannot be approved), so the CI fixer runs on an approved task.
func fixerReturnCISetup(t *testing.T) *ciFixEnv {
	t.Helper()
	e := &ciFixEnv{env: setup(t, "grep -q 'b task' shared.txt", runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"shared.txt": taskSide + "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	}), now: time.Unix(0, 0)}
	dir := t.TempDir()
	e.script, e.calls = filepath.Join(dir, "status.json"), filepath.Join(dir, "calls")
	ctx := context.Background()
	if err := e.o.Store.ApproveTask(ctx, taskID, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := publish.Publish(ctx, publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID}); err != nil {
		t.Fatal(err)
	}
	e.o.Cfg.OnUpdate = "echo https://example.test/pr/1"
	e.o.Cfg.Status = `{ sed -n 's/.*"head_sha":"\([^"]*\)".*/\1/p'; echo; } >> '` + e.calls + `'; cat '` + e.script + `' || exit 4`
	e.o.Cfg.StatusInterval = config.Duration{Duration: ciFixInterval}
	e.o.Cfg.CIFix = true
	e.o.Now = func() time.Time { return e.now }
	return e
}

func TestCIFixerClearsReturnStatusWhenItEnds(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "grep -q 'b task' shared.txt", runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"shared.txt": taskSide + "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	}, true)
	e.ciFixScript(t, "failure", ciFixChecks...)
	res := e.pass(t)
	if len(res.Fixed) != 1 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if got := fixerReturnRead(t, e.env); got.status != store.TaskPublished || got.returnStatus != "" {
		t.Errorf("after the CI fixer: %+v; want published with no return_status", got)
	}
}
