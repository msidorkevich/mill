package publish

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/flakyfix"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/store"
)

// gfhMakeFail is a gate command failing the make target lint-workflows.
const gfhMakeFail = `echo 'make: *** [Makefile:12: lint-workflows] Error 1'; exit 2`

// gfhTestFail is a gate command failing TestA of example.com/a.
const gfhTestFail = `printf -- '--- FAIL: TestA (0.01s)\nFAIL\texample.com/a\t0.1s\n'; exit 1`

// gfhFixture is the publish fixture with its gate set to cmd, without re-runs.
func gfhFixture(t *testing.T, cmd string) (Options, store.Task, store.Branch) {
	t.Helper()
	o, _, br := fixture(t)
	o.Cfg.CheckCmd = cmd
	o.Cfg.GateRerun = false
	o.Cfg.AutoApproveFlakyFix = false
	o.Cfg.Rerun = &config.RerunRule{Cmd: "go test -run {tests} {args}"}
	tk, err := o.Store.GetTask(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	return o, tk, br
}

// gfhDraft drafts an open fix goal for run and returns its id.
func gfhDraft(t *testing.T, o Options, br store.Branch, run gate.FlakyRun) string {
	t.Helper()
	ctx := context.Background()
	d := store.GateFlakyData{Attempt: 1, Commands: []string{run.Cmd}, Tests: map[string][]string{}}
	if len(run.Tests) > 0 {
		d.Tests[run.Cmd] = run.Tests
	}
	seq, err := o.Store.AppendEvent(ctx, "gate-flaky", "", "t1", d)
	if err != nil {
		t.Fatal(err)
	}
	p, err := flakyfix.Propose(ctx, o.Store, o.Cfg, flakyfix.Seen{TaskID: "t1", Where: "the sync gate", EventSeq: seq, Runs: []gate.FlakyRun{run}, Dir: o.Paths.Root, Head: br.HeadSHA})
	if err != nil {
		t.Fatal(err)
	}
	if p.New == "" {
		t.Fatalf("Propose created no goal: %+v", p)
	}
	return p.New
}

func gfhTestRun() gate.FlakyRun {
	return gate.FlakyRun{Cmd: "make check", Tests: []string{"TestA"}, LogPath: "/runs/t1/gate-1.log", Tail: "boom",
		Failed: []gate.TestCase{{Name: "TestA", Package: "example.com/a", File: "go.json"}}}
}

func gfhWantHeld(t *testing.T, err error, phase, goal string, br store.Branch) *FlakyGateError {
	t.Helper()
	var fe *FlakyGateError
	if !errors.As(err, &fe) {
		t.Fatalf("gate error = %v, want a FlakyGateError", err)
	}
	if fe.TaskID != "t1" || fe.Phase != phase || fe.Head != br.HeadSHA || len(fe.Goals) != 1 || fe.Goals[0] != goal {
		t.Errorf("held = %+v, want phase %s, head %s, goals [%s]", fe, phase, br.HeadSHA, goal)
	}
	if !strings.Contains(fe.Reason, "open goal "+goal+" fixes") || !strings.HasSuffix(fe.Reason, "mill retries this task when "+goal+" lands") {
		t.Errorf("reason = %q, want it to name %s and say the task is retried when it lands", fe.Reason, goal)
	}
	if len(fe.Commands) != 1 {
		t.Errorf("commands = %v, want the one failed command", fe.Commands)
	}
	return fe
}

func TestGateHeldForFixGoalSyncMakeTargetCovered(t *testing.T) {
	t.Parallel()
	o, tk, br := gfhFixture(t, gfhMakeFail)
	goal := gfhDraft(t, o, br, gate.FlakyRun{Cmd: "make lint-workflows", LogPath: "/runs/t1/gate-1.log", Tail: "boom"})
	g, err := GateAtHead(context.Background(), o, tk, br, "sync")
	if g.Passed {
		t.Fatalf("gate passed: %+v", g)
	}
	fe := gfhWantHeld(t, err, "sync", goal, br)
	if fe.Commands[0] != gfhMakeFail || !strings.Contains(fe.Reason, "make lint-workflows") {
		t.Errorf("held = %+v, want the make command and the target it fixes", fe)
	}
}

func TestGateHeldForFixGoalKeeperTestsCovered(t *testing.T) {
	t.Parallel()
	o, tk, br := gfhFixture(t, gfhTestFail)
	goal := gfhDraft(t, o, br, gfhTestRun())
	_, err := GateAtHead(context.Background(), o, tk, br, "keeper")
	fe := gfhWantHeld(t, err, "keeper", goal, br)
	if got := fe.Tests[gfhTestFail]; len(got) != 1 || got[0] != "TestA" {
		t.Errorf("tests = %v, want TestA for the failed command", fe.Tests)
	}
}

func TestGateHeldForFixGoalUncoveredFailureStaysFailed(t *testing.T) {
	t.Parallel()
	o, tk, br := gfhFixture(t, `printf -- '--- FAIL: TestB (0.01s)\nFAIL\texample.com/a\t0.1s\n'; exit 1`)
	gfhDraft(t, o, br, gfhTestRun())
	g, err := GateAtHead(context.Background(), o, tk, br, "sync")
	if err != nil {
		t.Fatalf("gate error = %v, want the failed gate", err)
	}
	if g.Passed || len(g.Commands) == 0 || g.Commands[0].Exit != 1 {
		t.Errorf("gate = %+v, want the failed gate unchanged", g)
	}
}

func TestGateHeldForFixGoalPublishFailureNotHeld(t *testing.T) {
	t.Parallel()
	o, tk, br := gfhFixture(t, gfhTestFail)
	gfhDraft(t, o, br, gfhTestRun())
	for _, phase := range []string{"publish", PhaseRebase} {
		g, err := GateAtHead(context.Background(), o, tk, br, phase)
		if err != nil {
			t.Fatalf("%s gate error = %v, want the failed gate", phase, err)
		}
		if g.Passed || len(g.Commands) == 0 || g.Commands[0].Exit != 1 {
			t.Errorf("%s gate = %+v, want the failed gate", phase, g)
		}
	}
}

func TestGateHeldForFixGoalMatcherErrorIsReturned(t *testing.T) {
	t.Parallel()
	o, tk, br := gfhFixture(t, gfhTestFail)
	g := gate.Result{Commands: []gate.CmdResult{{Cmd: gfhTestFail, Exit: 1, Tail: "--- FAIL: TestA (0.01s)\nFAIL\texample.com/a\t0.1s\n"}}}
	if err := o.Store.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := heldForFixGoal(context.Background(), o, tk, br, "sync", g)
	var fe *FlakyGateError
	if err == nil || errors.As(err, &fe) || got.Passed {
		t.Fatalf("gate = %+v, %v; want an error", got, err)
	}
	if !strings.Contains(err.Error(), "find whether an open fix goal covers the failures of the sync gate of t1") {
		t.Errorf("error = %v, want it to say what failed", err)
	}
}
