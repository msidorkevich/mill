package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// gateScopeCmd copies the gate's changed-files list to <task>.changed in the worktree's
// parent, or writes "unset" there when the gate has no list.
const gateScopeCmd = `out="../$(basename "$PWD").changed"; if [ -n "${MILL_GATE_CHANGED_FILES+x}" ]; then cp "$MILL_GATE_CHANGED_FILES" "$out"; else echo unset > "$out"; fi`

// gateScopeSeen is what the last gateScopeCmd of task id saw.
func gateScopeSeen(t *testing.T, e *env, id string) string {
	t.Helper()
	br, err := e.p.Store.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(br.Worktree + ".changed")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// gateScopeFullPass reports whether a full gate of task id would reuse a stored pass of the
// tree at the task's head.
func gateScopeFullPass(t *testing.T, e *env, id string) bool {
	t.Helper()
	ctx := context.Background()
	task, err := e.p.Store.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	_, ok, err := e.p.Store.PassedGate(ctx, gateReuseTree(t, e, id), store.GateFingerprint(e.p.Cfg.CheckCmd, task.Checks, e.p.Cfg.GateEnv, e.p.Cfg.TestReports))
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestGateScopeTaskGateListsTheFilesTheAttemptChanged(t *testing.T) {
	t.Parallel()
	step := impl(map[string]string{"hello.txt": "hello\n", "dir/new.txt": "new\n"})
	step.Shell = "mv README README.md"
	e := setup(t, gateScopeCmd, runner.Script{
		runner.RoleImplementer: {step},
		runner.RoleVerifier:    {verdict("pass")},
	}, nil)
	e.task(t, "a")
	e.runAll(t, "a")

	if got, want := gateScopeSeen(t, e, "a"), "README\nREADME.md\ndir/new.txt\nhello.txt\n"; got != want {
		t.Fatalf("changed files = %q, want %q", got, want)
	}
}

func TestGateScopeListsOnlyChangesSinceTheTaskStartAndMergeCheckHasNoList(t *testing.T) {
	t.Parallel()
	seen := filepath.Join(t.TempDir(), "merge-check")
	e := setup(t, gateScopeCmd, runner.Script{
		runner.RoleImplementer: {goalImpl("a.txt", "a\n"), goalImpl("b.txt", "b\n")},
		runner.RoleVerifier:    {verdict("pass"), verdict("pass")},
	}, func(c *config.Config) {
		c.MergeCheckCmd = `echo "list=${MILL_GATE_CHANGED_FILES-unset}" >> '` + seen + `'`
	})
	e.p.GateSlotPoll = time.Millisecond
	e.goal(t, nil, nil)
	e.runAll(t, "g1/a", "g1/b")

	for id, want := range map[string]string{"g1/a": "a.txt\n", "g1/b": "b.txt\n"} {
		if got := gateScopeSeen(t, e, id); got != want {
			t.Errorf("%s changed files = %q, want %q", id, got, want)
		}
	}
	b, err := os.ReadFile(seen)
	if err != nil {
		t.Fatalf("the merge check did not run: %v\n%s", err, e.out)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line != "list=unset" {
			t.Fatalf("merge check saw %q, want no changed-files list", line)
		}
	}
}

func TestGateScopePassIsReusedOnlyByAGateOfTheSameScope(t *testing.T) {
	t.Parallel()
	e, counter := gateReuseSetup(t, gateScopeCmd, 2, nil)
	e.task(t, "a")
	e.task(t, "b")
	e.runAll(t, "a", "b")

	if n := gateReuseRuns(t, counter); n != 1 {
		t.Fatalf("gate ran %d times, want 1 (b has the same tree and changed files)\n%s", n, e.out)
	}
	if gateScopeFullPass(t, e, "a") {
		t.Fatal("a full gate would reuse the pass of a scoped gate")
	}
}

func TestGateScopeFullPassIsNotReusedByATaskGate(t *testing.T) {
	t.Parallel()
	e, counter := gateReuseSetup(t, gateScopeCmd, 2, nil)
	e.task(t, "a")
	e.task(t, "b")
	e.runAll(t, "a")
	ctx := context.Background()
	// Store a pass of the same tree as a full gate would record it.
	full := store.GateFingerprint(e.p.Cfg.CheckCmd, nil, e.p.Cfg.GateEnv, e.p.Cfg.TestReports)
	tree := gateReuseTree(t, e, "a")
	if err := e.p.Store.RecordGatePass(ctx, tree, full, "a", nil); err != nil {
		t.Fatal(err)
	}
	// A scoped gate with another list, so that only the full pass could be reused.
	br, err := e.p.Store.GetBranch(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	// Task a gates its own head again: a queued task gate runs on the task's head only.
	task, err := e.p.Store.GetTask(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	gopts := gate.Options{Host: e.p.Host, Dir: br.Worktree, Cmds: []string{e.p.Cfg.CheckCmd}, LogDir: t.TempDir(), Timeout: e.p.Cfg.GateTimeout.Duration}
	gr, err := e.p.taskGate(ctx, task, 1, br.HeadSHA, br.HeadSHA, gopts)
	if err != nil || !gr.gate.Passed {
		t.Fatalf("gate = %+v, %v; want a pass", gr.gate, err)
	}

	if n := gateReuseRuns(t, counter); n != 2 {
		t.Fatalf("gate ran %d times, want 2 (the full pass is not reused)\n%s", n, e.out)
	}
	if got := gateScopeSeen(t, e, "a"); got != "" {
		t.Fatalf("changed files of an unchanged head = %q, want an empty list", got)
	}
}

func TestGateScopeFailingDiffFailsTheGate(t *testing.T) {
	t.Parallel()
	e, counter := gateReuseSetup(t, gateScopeCmd, 1, nil)
	e.task(t, "a")
	e.runAll(t, "a")
	ctx := context.Background()
	br, err := e.p.Store.GetBranch(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	task, err := e.p.Store.GetTask(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	events := len(gateReuseGateEvents(t, e.p.Store, "a"))
	missing := strings.Repeat("1", 40)
	gopts := gate.Options{Host: e.p.Host, Dir: br.Worktree, Cmds: []string{e.p.Cfg.CheckCmd}, LogDir: t.TempDir(), Timeout: e.p.Cfg.GateTimeout.Duration}
	gr, err := e.p.taskGate(ctx, task, 2, missing, br.HeadSHA, gopts)

	if err == nil {
		t.Fatalf("gate = %+v, want an error", gr.gate)
	}
	for _, want := range []string{"task a", "git diff --name-only " + missing + "..." + br.HeadSHA, "retry the task"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %q", err, want)
		}
	}
	if gr.gate.Passed || gr.pass != nil {
		t.Fatalf("gate = %+v, pass = %+v, want no pass", gr.gate, gr.pass)
	}
	if n := gateReuseRuns(t, counter); n != 1 {
		t.Fatalf("gate ran %d times, want 1 (no command after the failed diff)", n)
	}
	if n := len(gateReuseGateEvents(t, e.p.Store, "a")); n != events {
		t.Fatalf("task-gate events = %d, want %d", n, events)
	}
}

func TestFullTaskGateDoesNotJoinAProbesFailingCommandOfTheSameTree(t *testing.T) {
	t.Parallel()
	e, counter := gateReuseSetup(t, "true", 1, nil)
	e.task(t, "a")
	e.runAll(t, "a")
	ctx := context.Background()
	task, err := e.p.Store.GetTask(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	br, err := e.p.Store.GetBranch(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	// A probe of the task's head with the fingerprint of a full task gate fails once released.
	barrier := t.TempDir()
	full := store.GateFingerprint(e.p.Cfg.CheckCmd, task.Checks, e.p.Cfg.GateEnv, e.p.Cfg.TestReports)
	probe := gatecmd.Input{Commit: br.HeadSHA, Cmds: []string{testenv.WaitForFileUntilGoneScript(barrier, "go") + "; exit 1"},
		Fingerprint: full, LogDir: t.TempDir(), Root: e.root}
	probeID, err := gatecmd.Queue(ctx, e.p.Store, probe, 0, "probe", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	testenv.Eventually(t, "the probe to run", func() bool {
		c, err := e.p.Store.CommandByID(ctx, probeID)
		return err == nil && c.State == store.CommandRunning
	})

	type result struct {
		gr  gateRun
		err error
	}
	done := make(chan result, 1)
	end := make(chan struct{})
	go func() {
		defer close(end)
		gopts := gate.Options{Host: e.p.Host, Dir: br.Worktree, Cmds: []string{e.p.Cfg.CheckCmd}, LogDir: t.TempDir(), Timeout: e.p.Cfg.GateTimeout.Duration}
		gr, err := e.p.taskGateFull(ctx, task, 2, br.BaseSHA, br.HeadSHA, gopts, "publish")
		done <- result{gr, err}
	}()
	// Joined or not, the task waits for a gate command; joined, it would end with the probe's
	// failure once the probe is released.
	testenv.EventuallyUntil(t, "the task to wait for its gate", func() bool {
		cur, err := e.p.Store.GetTask(ctx, "a")
		return err == nil && cur.Phase == store.PhaseGateWait
	}, testenv.End{What: "the task gate returned", C: end})
	if err := os.WriteFile(filepath.Join(barrier, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r := testenv.Receive(t, "the task gate to end", done)
	if r.err != nil || !r.gr.gate.Passed {
		t.Fatalf("gate = %+v, %v; want the task's own passing gate, not the probe's failure\n%s", r.gr.gate, r.err, e.out)
	}
	if n := gateReuseRuns(t, counter); n != 2 {
		t.Fatalf("check_cmd ran %d times, want 2 (the attempt's gate and the task's own full gate)\n%s", n, e.out)
	}
}
