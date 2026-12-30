package gatecmd

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/gate"
)

func TestRunSpecRunsOnceThenReusesItsRecordedPass(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	cmd, _ := e.gateCmd(t, 0)
	in := e.input(t, cmd)
	in.Dir = e.wt

	out, err := RunSpec(ctx, e.d, in, Hooks{Prefix: taskID})
	if err != nil || !out.Result.Passed || out.Reused {
		t.Fatalf("first RunSpec = %+v, %v; want a pass that ran", out, err)
	}
	var from string
	out, err = RunSpec(ctx, e.d, in, Hooks{Prefix: taskID, OnReuse: func(_ context.Context, _ gate.Result, f string) error { from = f; return nil }})
	if err != nil || !out.Result.Passed || !out.Reused || from != taskID {
		t.Fatalf("second RunSpec = %+v (reused from %q), %v; want a reuse of the pass recorded by %s", out, from, err, taskID)
	}
	if n := e.runs(t); n != 1 {
		t.Fatalf("the gate command ran %d times; want 1", n)
	}
}

func TestRunSpecRedGateIsNotRecordedAndRunsAgain(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	cmd, _ := e.gateCmd(t, 1)
	in := e.input(t, cmd)
	in.Dir = e.wt

	for i := 1; i <= 2; i++ {
		out, err := RunSpec(ctx, e.d, in, Hooks{Prefix: taskID})
		if err != nil || out.Result.Passed || out.Reused {
			t.Fatalf("RunSpec %d = %+v, %v; want a red gate that ran", i, out, err)
		}
	}
	if n := e.runs(t); n != 2 {
		t.Fatalf("the failing gate command ran %d times; want 2 (a failure is never reused)", n)
	}
}
