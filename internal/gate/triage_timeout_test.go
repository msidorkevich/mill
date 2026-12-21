package gate

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// triageTimeoutCmd returns a command that, the first time, runs first, creates the file
// started and waits until it is killed; later runs run again.
func triageTimeoutCmd(t *testing.T, first, again string) (cmd, started string) {
	t.Helper()
	dir := t.TempDir()
	started = filepath.Join(dir, "started")
	cmd = "if [ -e " + testenv.Quote(started) + " ]; then " + again + "; else " + first + "; : > " +
		testenv.Quote(started) + "; " + testenv.WaitForFileUntilGoneScript(dir, "never") + "; fi"
	return cmd, started
}

// triageTimeoutRun runs o with a timeout that the command creating started hits, then
// triages the failed gate with a timeout no re-run reaches. It returns the outcome and the
// commands OnFlaky got.
func triageTimeoutRun(t *testing.T, o Options, started string) (out TriageOutcome, flaky []string) {
	t.Helper()
	first := o
	first.Host, first.Timeout = newHostWaitStarted(t, started), time.Millisecond
	g := Run(context.Background(), first)
	i := len(g.Commands) - 1
	if g.Passed || g.Commands[i].Error != "timed out after 1ms" {
		t.Fatalf("first run = %+v, want a timeout", g)
	}
	tr := &Triage{Rerun: true, OnFlaky: func(cmds []string, _ map[string][]string, _ []FlakyRun) error {
		flaky = append(flaky, cmds...)
		return nil
	}}
	out, err := triage(context.Background(), tr, o, nil, g)
	if err != nil {
		t.Fatal(err)
	}
	return out, flaky
}

// triageTimeoutWantLoad checks that cmd passed on a re-run as load, not as flaky.
func triageTimeoutWantLoad(t *testing.T, out TriageOutcome, onFlaky []string, cmd string) {
	t.Helper()
	if !out.Gate.Passed || len(out.Failed) != 0 {
		t.Errorf("gate = %+v, failed %v; want a pass", out.Gate, out.Failed)
	}
	if !slices.Equal(out.Load, []string{cmd}) {
		t.Errorf("load = %q, want %q", out.Load, cmd)
	}
	if out.Flaky != nil || out.FlakyRuns != nil || out.FlakyTests != nil || onFlaky != nil {
		t.Errorf("flaky = %q, runs %+v, tests %v, OnFlaky got %q; want nothing", out.Flaky, out.FlakyRuns, out.FlakyTests, onFlaky)
	}
}

func TestTriageTimeoutPassingOnRerunIsLoadNotFlaky(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, first string }{
		{name: "no output", first: ":"},
		{name: "only a package failure", first: `printf 'FAIL\texample.com/pkg\t0.01s\n'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd, started := triageTimeoutCmd(t, tc.first, "true")
			out, onFlaky := triageTimeoutRun(t, checkCmd(t, cmd), started)
			triageTimeoutWantLoad(t, out, onFlaky, cmd)
		})
	}
}

func TestTriageTimeoutKilledBySignalPassingOnRerunIsLoadNotFlaky(t *testing.T) {
	t.Parallel()
	marker := testenv.Quote(filepath.Join(t.TempDir(), "ran"))
	cmd := "[ -e " + marker + " ] || { : > " + marker + "; kill -KILL $$; }"
	var onFlaky []string
	out, err := Check(context.Background(), Request{
		Options: checkCmd(t, cmd),
		Triage: &Triage{Rerun: true, OnFlaky: func(cmds []string, _ map[string][]string, _ []FlakyRun) error {
			onFlaky = cmds
			return nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := out.Result.Commands[0].Error; got != "killed by a signal" {
		t.Fatalf("first run error = %q, want killed by a signal", got)
	}
	triageTimeoutWantLoad(t, *out.Triage, onFlaky, cmd)
}

func TestTriageTimeoutWithFailingTestsIsFlaky(t *testing.T) {
	t.Parallel()
	cmd, started := triageTimeoutCmd(t, `printf -- '--- FAIL: TestA (0.00s)\n'`, "true")
	out, onFlaky := triageTimeoutRun(t, checkCmd(t, cmd), started)
	want := []string{cmd}
	if !out.Gate.Passed || out.Load != nil || !slices.Equal(out.Flaky, want) || !slices.Equal(onFlaky, want) {
		t.Fatalf("triage = %+v, OnFlaky got %q; want a pass with a flaky command", out, onFlaky)
	}
	if !slices.Equal(out.FlakyTests[cmd], []string{"TestA"}) {
		t.Errorf("flaky tests = %v, want TestA", out.FlakyTests)
	}
}

func TestTriageTimeoutFailingAgainIsAnOrdinaryFailure(t *testing.T) {
	t.Parallel()
	cmd, started := triageTimeoutCmd(t, ":", "exit 1")
	out, onFlaky := triageTimeoutRun(t, checkCmd(t, cmd), started)
	if out.Gate.Passed || !slices.Equal(out.Failed, []int{0}) || out.Gate.Reason != "failed: "+cmd {
		t.Errorf("triage = %+v, want an ordinary failure", out)
	}
	if out.Load != nil || out.Flaky != nil || onFlaky != nil {
		t.Errorf("load = %q, flaky = %q, OnFlaky got %q; want nothing", out.Load, out.Flaky, onFlaky)
	}
}

func TestTriageTimeoutLoadStaysWhenSkippedCommandsRun(t *testing.T) {
	t.Parallel()
	cmd, started := triageTimeoutCmd(t, ":", "true")
	o := checkCmd(t, "true")
	o.Cmds, o.NarrowFirst = []string{"true", cmd}, 1
	out, onFlaky := triageTimeoutRun(t, o, started)
	triageTimeoutWantLoad(t, out, onFlaky, cmd)
	if c := out.Gate.Commands[0]; !c.Passed() {
		t.Errorf("skipped command = %+v, want it run and passed", c)
	}
}
