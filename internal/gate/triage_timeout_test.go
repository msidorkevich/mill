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

// goTestDeadlineCmd returns a command that, the first time, runs first and fails; later runs
// pass.
func goTestDeadlineCmd(t *testing.T, first string) string {
	t.Helper()
	marker := testenv.Quote(filepath.Join(t.TempDir(), "ran"))
	return "[ -e " + marker + " ] || { : > " + marker + "; " + first + "; exit 1; }"
}

// goTestDeadlineCheck runs cmd through Check with re-runs and returns the outcome and the
// commands OnFlaky got.
func goTestDeadlineCheck(t *testing.T, cmd string) (TriageOutcome, []string) {
	t.Helper()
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
	if out.Triage == nil {
		t.Fatalf("check = %+v, want a triaged failure", out)
	}
	return *out.Triage, onFlaky
}

func TestTriageGoTestBinaryDeadlinePassingOnRerunIsLoadNotFlaky(t *testing.T) {
	t.Parallel()
	// A test whose hang guard fired just before the binary's deadline, then go test's own
	// timeout panic, as `go test` prints them.
	cmd := goTestDeadlineCmd(t, `printf -- '--- FAIL: TestWaits (1190.00s)\n    a_test.go:9: the requested retry did not run\npanic: test timed out after 20m0s\n\trunning tests:\n\t\tTestSlow (19m50s)\nFAIL\texample.com/pkg\t1200.01s\n'`)
	out, onFlaky := goTestDeadlineCheck(t, cmd)
	triageTimeoutWantLoad(t, out, onFlaky, cmd)
}

func TestTriageGoTestBinaryDeadlineInReportPassingOnRerunIsLoadNotFlaky(t *testing.T) {
	t.Parallel()
	report := `{"Action":"run","Package":"example.com/pkg","Test":"TestWaits"}\n` +
		`{"Action":"output","Package":"example.com/pkg","Test":"TestWaits","Output":"    a_test.go:9: the requested retry did not run\\n"}\n` +
		`{"Action":"fail","Package":"example.com/pkg","Test":"TestWaits","Elapsed":1190}\n` +
		`{"Action":"run","Package":"example.com/pkg","Test":"TestSlow"}\n` +
		`{"Action":"output","Package":"example.com/pkg","Test":"TestSlow","Output":"panic: test timed out after 20m0s\\n"}\n` +
		`{"Action":"fail","Package":"example.com/pkg","Elapsed":1200}\n`
	cmd := goTestDeadlineCmd(t, `printf '`+report+`' > "$MILL_TEST_REPORT_DIR/go-test.json"`)
	out, onFlaky := goTestDeadlineCheck(t, cmd)
	triageTimeoutWantLoad(t, out, onFlaky, cmd)
}

// goTestDeadlineWantFlaky checks that cmd passed on a re-run as flaky, with only the tests
// want, not as load.
func goTestDeadlineWantFlaky(t *testing.T, out TriageOutcome, onFlaky []string, cmd string, want []string) {
	t.Helper()
	cmds := []string{cmd}
	if !out.Gate.Passed || out.Load != nil || !slices.Equal(out.Flaky, cmds) || !slices.Equal(onFlaky, cmds) {
		t.Fatalf("triage = %+v, OnFlaky got %q; want a pass with a flaky command", out, onFlaky)
	}
	if !slices.Equal(out.FlakyTests[cmd], want) {
		t.Errorf("flaky tests = %v, want %q", out.FlakyTests, want)
	}
}

func TestTriageGoTestDeadlineInOnePackageKeepsAnotherPackagesFailureFlaky(t *testing.T) {
	t.Parallel()
	// example.com/b fails on its own; example.com/a runs out of its -timeout, as `go test
	// ./...` prints them.
	cmd := goTestDeadlineCmd(t, `printf -- '--- FAIL: TestOther (0.10s)\n    b_test.go:5: got 1, want 2\nFAIL\nFAIL\texample.com/b\t0.20s\n`+
		`--- FAIL: TestWaits (1190.00s)\n    a_test.go:9: the requested retry did not run\npanic: test timed out after 20m0s\n\trunning tests:\n\t\tTestSlow (19m50s)\nFAIL\texample.com/a\t1200.01s\n'`)
	out, onFlaky := goTestDeadlineCheck(t, cmd)
	goTestDeadlineWantFlaky(t, out, onFlaky, cmd, []string{"TestOther"})
}

func TestTriageGoTestDeadlineInOneReportPackageKeepsAnotherPackagesFailureFlaky(t *testing.T) {
	t.Parallel()
	report := `{"Action":"run","Package":"example.com/b","Test":"TestOther"}\n` +
		`{"Action":"output","Package":"example.com/b","Test":"TestOther","Output":"    b_test.go:5: got 1, want 2\\n"}\n` +
		`{"Action":"fail","Package":"example.com/b","Test":"TestOther","Elapsed":0.1}\n` +
		`{"Action":"fail","Package":"example.com/b","Elapsed":0.2}\n` +
		`{"Action":"run","Package":"example.com/a","Test":"TestWaits"}\n` +
		`{"Action":"fail","Package":"example.com/a","Test":"TestWaits","Elapsed":1190}\n` +
		`{"Action":"run","Package":"example.com/a","Test":"TestSlow"}\n` +
		`{"Action":"output","Package":"example.com/a","Test":"TestSlow","Output":"panic: test timed out after 20m0s\\n"}\n` +
		`{"Action":"fail","Package":"example.com/a","Elapsed":1200}\n`
	cmd := goTestDeadlineCmd(t, `printf '`+report+`' > "$MILL_TEST_REPORT_DIR/go-test.json"`)
	out, onFlaky := goTestDeadlineCheck(t, cmd)
	goTestDeadlineWantFlaky(t, out, onFlaky, cmd, []string{"TestOther"})
}

func TestTriageFailingTestWithoutGoTestDeadlineIsFlaky(t *testing.T) {
	t.Parallel()
	cmd := goTestDeadlineCmd(t, `printf -- '--- FAIL: TestWaits (0.10s)\nFAIL\texample.com/pkg\t0.20s\n'`)
	out, onFlaky := goTestDeadlineCheck(t, cmd)
	want := []string{cmd}
	if !out.Gate.Passed || out.Load != nil || !slices.Equal(out.Flaky, want) || !slices.Equal(onFlaky, want) {
		t.Fatalf("triage = %+v, OnFlaky got %q; want a pass with a flaky command", out, onFlaky)
	}
}
