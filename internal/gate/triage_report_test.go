package gate

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// triageReportMode says how a fake command reports its failing tests.
type triageReportMode string

const (
	triageReportText   triageReportMode = "text"   // go test text on stdout, no report
	triageReportReport triageReportMode = "report" // dots on stdout, go -json report in $MILL_TEST_REPORT_DIR
)

var triageReportModes = []triageReportMode{triageReportText, triageReportReport}

// triageReportFail is a shell line that reports tests failing in mode, then fails.
func triageReportFail(mode triageReportMode, tests ...string) string {
	if mode == triageReportText {
		return triageGoFail(tests...)
	}
	var b strings.Builder
	b.WriteString(`{"Action":"start","Package":"example.com/pkg"}\n`)
	for _, x := range tests {
		b.WriteString(`{"Action":"run","Package":"example.com/pkg","Test":"` + x + `"}\n`)
		b.WriteString(`{"Action":"fail","Package":"example.com/pkg","Test":"` + x + `","Elapsed":0}\n`)
	}
	b.WriteString(`{"Action":"fail","Package":"example.com/pkg","Elapsed":0.01}\n`)
	return "printf -- '" + b.String() + "' > \"$MILL_TEST_REPORT_DIR/go.json\"; echo ...; exit 1"
}

// triageReportCmd is triageCmd with millisecond reaping. Its commands leave no process
// behind, so no outcome depends on the grace.
func triageReportCmd(t *testing.T, body string) Options {
	t.Helper()
	o := triageCmd(t, body)
	o.ReapGrace, o.ReapPoll = 50*time.Millisecond, 5*time.Millisecond
	return o
}

func TestFailedTestsPrefersReportAndFallsBackToLog(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "gate.log")
	if err := os.WriteFile(log, []byte("--- FAIL: TestLog (0.00s)\nFAIL\texample.com/pkg\t0.01s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep := &TestReport{Failed: []TestCase{{Package: "example.com/pkg", Name: "TestReport"}}}

	got, ok, err := FailedTests(CmdResult{LogPath: log, Tests: rep})
	if err != nil || !ok || !slices.Equal(got, []string{"TestReport"}) {
		t.Errorf("with report: %v, %v, %v; want [TestReport] from the report", got, ok, err)
	}
	got, ok, err = FailedTests(CmdResult{LogPath: log})
	if err != nil || !ok || !slices.Equal(got, []string{"TestLog"}) {
		t.Errorf("without report: %v, %v, %v; want [TestLog] from the log", got, ok, err)
	}
	got, ok, err = FailedTests(CmdResult{LogPath: log, Tests: &TestReport{}})
	if err != nil || ok || len(got) != 0 {
		t.Errorf("report without failures: %v, %v, %v; want none and not ok", got, ok, err)
	}
	if _, _, err := FailedTests(CmdResult{LogPath: filepath.Join(t.TempDir(), "missing.log")}); err == nil {
		t.Error("missing log without report: want an error")
	}
}

// triageReportCompare runs a gate whose command fails head and base with the given
// reporting modes and returns the triage's go test comparisons.
func triageReportCompare(t *testing.T, head, base triageReportMode) map[int]TestComparison {
	t.Helper()
	opts := triageReportCmd(t, `if [ -e `+triageBaseMarker+` ]; then `+triageReportFail(base, "TestB", "TestC")+`; fi
`+triageReportFail(head, "TestA", "TestB"))
	b := &triageBase{t: t}
	out, err := Check(context.Background(), Request{
		Options: opts,
		Triage:  &Triage{CheckBase: true, BaseDir: b.dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	if head == triageReportReport && out.Result.Commands[0].Tests == nil {
		t.Fatalf("head run has no report: %+v", out.Result.Commands[0])
	}
	return out.Triage.TestComparisons
}

func TestTriageReportComparesGoTestsAsText(t *testing.T) {
	t.Parallel()
	want := map[int]TestComparison{0: {
		Head: []string{"TestA", "TestB"}, Base: []string{"TestB", "TestC"},
		HeadOnly: []string{"TestA"}, BaseOnly: []string{"TestC"}, Shared: []string{"TestB"},
	}}
	for _, head := range triageReportModes {
		for _, base := range triageReportModes {
			t.Run(string(head)+" head, "+string(base)+" base", func(t *testing.T) {
				t.Parallel()
				if got := triageReportCompare(t, head, base); !reflect.DeepEqual(got, want) {
					t.Errorf("go tests = %+v, want %+v", got, want)
				}
			})
		}
	}
}

func TestTriageReportDisjointRunsAsText(t *testing.T) {
	t.Parallel()
	for _, mode := range triageReportModes {
		t.Run(string(mode)+" real test", func(t *testing.T) {
			t.Parallel()
			opts := triageReportCmd(t, `case $n in
1) `+triageReportFail(mode, "TestA")+`;;
2) `+triageReportFail(mode, "TestB")+`;;
*) `+triageReportFail(mode, "TestA", "TestC")+`;;
esac`)
			out, err := Check(context.Background(), Request{
				Options: opts,
				Triage: &Triage{Rerun: true, OnFlaky: func([]string, map[string][]string, []FlakyRun) error {
					t.Error("OnFlaky called without a flaky command")
					return nil
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if runs := triageRuns(t, opts); runs != 3 {
				t.Errorf("the command ran %d times, want 3", runs)
			}
			tr := out.Triage
			if tr.Gate.Passed || !slices.Equal(tr.Failed, []int{0}) || len(tr.Flaky) != 0 {
				t.Errorf("triage = %+v, want command 0 still failing", tr)
			}
			if !reflect.DeepEqual(tr.RealTests, map[int][]string{0: {"TestA"}}) {
				t.Errorf("real tests = %v, want TestA", tr.RealTests)
			}
		})
		t.Run(string(mode)+" flaky tests", func(t *testing.T) {
			t.Parallel()
			opts := triageReportCmd(t, `case $n in
1) `+triageReportFail(mode, "TestA")+`;;
2) `+triageReportFail(mode, "TestB")+`;;
*) `+triageReportFail(mode, "TestC")+`;;
esac`)
			var gotTests map[string][]string
			out, err := Check(context.Background(), Request{
				Options: opts,
				Triage: &Triage{Rerun: true, OnFlaky: func(_ []string, tests map[string][]string, _ []FlakyRun) error {
					gotTests = tests
					return nil
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if runs := triageRuns(t, opts); runs != 3 {
				t.Errorf("the command ran %d times, want 3", runs)
			}
			want := map[string][]string{opts.Cmds[0]: {"TestA", "TestB", "TestC"}}
			if !out.Triage.Gate.Passed || !reflect.DeepEqual(gotTests, want) || !reflect.DeepEqual(out.Triage.FlakyTests, want) {
				t.Errorf("triage = %+v, OnFlaky tests %v; want a pass with flaky tests %v", out.Triage, gotTests, want)
			}
		})
		t.Run(string(mode)+" shared test is no disjoint run", func(t *testing.T) {
			t.Parallel()
			opts := triageReportCmd(t, `case $n in
1) `+triageReportFail(mode, "TestA")+`;;
*) `+triageReportFail(mode, "TestA", "TestB")+`;;
esac`)
			out, err := Check(context.Background(), Request{Options: opts, Triage: &Triage{Rerun: true}})
			if err != nil {
				t.Fatal(err)
			}
			if runs := triageRuns(t, opts); runs != 2 {
				t.Errorf("the command ran %d times, want 2", runs)
			}
			if tr := out.Triage; tr.Gate.Passed || !slices.Equal(tr.Failed, []int{0}) || tr.RealTests != nil {
				t.Errorf("triage = %+v, want command 0 failing without real tests", tr)
			}
		})
	}
}

func TestTriageReportWithoutFailuresComparesWholeCommand(t *testing.T) {
	t.Parallel()
	// The report shows only passing tests and the output no go test failures: neither
	// tells which tests failed, so there is no per-test comparison.
	pass := `printf -- '{"Action":"run","Package":"example.com/pkg","Test":"TestA"}\n{"Action":"pass","Package":"example.com/pkg","Test":"TestA"}\n' > "$MILL_TEST_REPORT_DIR/go.json"; echo ...; exit 1`
	opts := triageReportCmd(t, pass)
	b := &triageBase{t: t}
	out, err := Check(context.Background(), Request{
		Options: opts,
		Triage:  &Triage{Rerun: true, CheckBase: true, BaseDir: b.dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	tr := out.Triage
	if out.Result.Commands[0].Tests == nil {
		t.Fatalf("head run has no report: %+v", out.Result.Commands[0])
	}
	if runs := triageRuns(t, opts); runs != 3 {
		t.Errorf("the command ran %d times, want 3 (gate, re-run, base)", runs)
	}
	if len(tr.Base.Commands) != 1 || tr.Base.Commands[0].Passed() {
		t.Errorf("base = %+v, want the command failing there", tr.Base)
	}
	if len(tr.TestComparisons) != 0 || tr.RealTests != nil || !slices.Equal(tr.Failed, []int{0}) {
		t.Errorf("triage = %+v, want a whole-command failure without go test comparison", tr)
	}
}
