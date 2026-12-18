package gate

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// reportDirOpts is a gate on the exec host with millisecond reaping. Its commands leave no
// process behind, so no outcome depends on the grace.
func reportDirOpts(t *testing.T, cmds ...string) Options {
	t.Helper()
	o := opts(t, cmds...)
	o.ReapGrace, o.ReapPoll = 50*time.Millisecond, 5*time.Millisecond
	return o
}

// reportDirFixture returns the absolute path of a copy of a report fixture in a temporary directory.
func reportDirFixture(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(reportDir(t, name), name)
}

// reportDirShellQuote quotes s for /bin/sh.
func reportDirShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func TestReportDirCommandSeesNewEmptyDirUnderLogDir(t *testing.T) {
	t.Parallel()
	o := reportDirOpts(t, `test -d "$MILL_TEST_REPORT_DIR" && test -z "$(ls -A "$MILL_TEST_REPORT_DIR")" && echo "$MILL_TEST_REPORT_DIR"`)
	r := Run(context.Background(), o)
	if !r.Passed {
		t.Fatalf("command did not see an existing empty directory: %+v", r)
	}
	c := r.Commands[0]
	want := filepath.Join(o.LogDir, "gate-1.reports")
	if c.Tail != want || c.ReportDir != want {
		t.Fatalf("MILL_TEST_REPORT_DIR = %q, ReportDir = %q, want %q", c.Tail, c.ReportDir, want)
	}
	if !filepath.IsAbs(c.Tail) {
		t.Fatalf("MILL_TEST_REPORT_DIR %q is not absolute", c.Tail)
	}
}

func TestReportDirGoTestJSONReportFillsTests(t *testing.T) {
	t.Parallel()
	fx := reportDirFixture(t, "go-test.json")
	o := reportDirOpts(t, "cp "+reportDirShellQuote(fx)+` "$MILL_TEST_REPORT_DIR/go-test.json"; exit 1`)
	r := Run(context.Background(), o)
	c := r.Commands[0]
	if r.Passed || c.Exit != 1 {
		t.Fatalf("result = %+v", r)
	}
	want, _ := ReadReports(reportDir(t, "go-test.json"))
	if c.Tests == nil || len(c.Tests.Failed) == 0 {
		t.Fatalf("Tests = %+v, want the failures from the report", c.Tests)
	}
	if strings.Join(c.Tests.Files, ",") != "go-test.json" {
		t.Fatalf("Files = %v", c.Tests.Files)
	}
	got, wantKeys := strings.Join(c.Tests.FailedKeys(), "\n"), strings.Join(want.FailedKeys(), "\n")
	if got != wantKeys {
		t.Fatalf("failed keys = %q, want %q", got, wantKeys)
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"tests":`) {
		t.Fatalf("JSON lacks tests: %s", b)
	}
}

func TestReportDirNoReportLeavesTestsNil(t *testing.T) {
	t.Parallel()
	r := Run(context.Background(), reportDirOpts(t, "echo hi"))
	c := r.Commands[0]
	if !r.Passed || c.Tests != nil || c.Note != "" {
		t.Fatalf("result = %+v", c)
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"tests"`) {
		t.Fatalf("JSON has tests without a report: %s", b)
	}
}

func TestReportDirMalformedReportIsNotedAndNeverFailsTheGate(t *testing.T) {
	t.Parallel()
	fx := reportDirFixture(t, "malformed.json")
	r := Run(context.Background(), reportDirOpts(t, "cp "+reportDirShellQuote(fx)+` "$MILL_TEST_REPORT_DIR/bad.json"`))
	c := r.Commands[0]
	if !r.Passed || c.Exit != 0 || c.Error != "" {
		t.Fatalf("malformed report failed the gate: %+v", r)
	}
	if c.Tests != nil {
		t.Fatalf("Tests = %+v, want nil", c.Tests)
	}
	if !strings.Contains(c.Note, "report bad.json") {
		t.Fatalf("note = %q, want the parse problem", c.Note)
	}

	r = Run(context.Background(), reportDirOpts(t, "cp "+reportDirShellQuote(fx)+` "$MILL_TEST_REPORT_DIR/bad.json"; exit 3`))
	if c := r.Commands[0]; r.Passed || c.Exit != 3 || c.Tests != nil || !strings.Contains(c.Note, "report bad.json") {
		t.Fatalf("failing command with a malformed report = %+v", c)
	}
}

func TestReportDirDistinctPerCommandAndRun(t *testing.T) {
	t.Parallel()
	o := reportDirOpts(t, `touch "$MILL_TEST_REPORT_DIR/mine"; echo "$MILL_TEST_REPORT_DIR"`, `ls -A "$MILL_TEST_REPORT_DIR"; echo "$MILL_TEST_REPORT_DIR"`)
	r1 := Run(context.Background(), o)
	r2 := Run(context.Background(), o)
	if !r1.Passed || !r2.Passed {
		t.Fatalf("runs = %+v, %+v", r1, r2)
	}
	want := []string{
		filepath.Join(o.LogDir, "gate-1.reports"),
		filepath.Join(o.LogDir, "gate-2.reports"),
		filepath.Join(o.LogDir, "gate-1.2.reports"),
		filepath.Join(o.LogDir, "gate-2.2.reports"),
	}
	got := []string{r1.Commands[0].ReportDir, r1.Commands[1].ReportDir, r2.Commands[0].ReportDir, r2.Commands[1].ReportDir}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("report dirs = %v, want %v", got, want)
		}
	}
	// The second command of each run saw its own empty directory.
	for _, c := range []CmdResult{r1.Commands[1], r2.Commands[1]} {
		if c.Tail != c.ReportDir {
			t.Fatalf("second command saw files in its directory: %q", c.Tail)
		}
	}
}

func TestReportDirReplacesOuterVariable(t *testing.T) {
	t.Parallel()
	o := reportDirOpts(t, `env | grep -c '^MILL_TEST_REPORT_DIR='; echo "$MILL_TEST_REPORT_DIR"`)
	outer := t.TempDir()
	o.Env = append(o.Env, "MILL_TEST_REPORT_DIR="+outer)
	r := Run(context.Background(), o)
	c := r.Commands[0]
	want := "1\n" + filepath.Join(o.LogDir, "gate-1.reports")
	if !r.Passed || c.Tail != want {
		t.Fatalf("tail = %q, want %q", c.Tail, want)
	}
}

func TestReportDirCreationFailureIsNotedAndCommandRuns(t *testing.T) {
	t.Parallel()
	o := reportDirOpts(t, `echo "dir=${MILL_TEST_REPORT_DIR-unset}"`)
	o.Env = append(o.Env, "MILL_TEST_REPORT_DIR="+t.TempDir())
	// A dangling symlink at the directory's name: os.Stat sees nothing there, so the gate
	// still picks gate-1.log, but os.Mkdir fails.
	if err := os.Symlink(filepath.Join(o.LogDir, "missing", "x"), filepath.Join(o.LogDir, "gate-1.reports")); err != nil {
		t.Fatal(err)
	}
	r := Run(context.Background(), o)
	c := r.Commands[0]
	if !r.Passed || c.Tail != "dir=unset" {
		t.Fatalf("command did not run without the variable: %+v", c)
	}
	if c.ReportDir != "" || c.Tests != nil {
		t.Fatalf("ReportDir = %q, Tests = %+v", c.ReportDir, c.Tests)
	}
	if !strings.Contains(c.Note, "could not create the test reports directory") {
		t.Fatalf("note = %q", c.Note)
	}
}

func TestReportDirCreatesMissingLogDir(t *testing.T) {
	t.Parallel()
	o := reportDirOpts(t, `test -d "$MILL_TEST_REPORT_DIR"`)
	o.LogDir = filepath.Join(o.LogDir, "runs", "t1", "sync")
	r := Run(context.Background(), o)
	c := r.Commands[0]
	if !r.Passed || c.Note != "" {
		t.Fatalf("result = %+v, want a pass without a note", r)
	}
	if want := filepath.Join(o.LogDir, "gate-1.reports"); c.ReportDir != want {
		t.Fatalf("ReportDir = %q, want %q", c.ReportDir, want)
	}
}
