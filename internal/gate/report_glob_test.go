package gate

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const reportGlobGradle = "**/build/test-results/**/TEST-*.xml"

// reportGlobCalcXML is a Gradle JUnit 5 report with one failing and one passing test.
const reportGlobCalcXML = `<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="demo.CalcTest" tests="2" skipped="0" failures="1" errors="0">
  <testcase name="addsTwoNumbers()" classname="demo.CalcTest" time="0.004">
    <failure message="expected: &lt;3&gt; but was: &lt;4&gt;" type="org.opentest4j.AssertionFailedError">expected: &lt;3&gt; but was: &lt;4&gt;
	at demo.CalcTest.addsTwoNumbers(CalcTest.java:12)
</failure>
  </testcase>
  <testcase name="subtracts()" classname="demo.CalcTest" time="0.001"/>
</testsuite>
`

// reportGlobOpts is a gate on the exec host with millisecond reaping that reads globs.
func reportGlobOpts(t *testing.T, globs []string, cmds ...string) Options {
	t.Helper()
	o := reportDirOpts(t, cmds...)
	o.TestReports = globs
	return o
}

// reportGlobSource writes content to a file outside the worktree and returns its quoted path,
// for a gate command to copy.
func reportGlobSource(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return reportDirShellQuote(p)
}

// reportGlobCopy is a shell command that copies src to rel inside the worktree, with an mtime
// far after the start of any command: a file system may stamp files with a clock that lags a
// few milliseconds behind time.Now, which would make the report of a fast command stale.
func reportGlobCopy(src, rel string) string {
	return "mkdir -p " + reportDirShellQuote(filepath.Dir(rel)) + " && cp " + src + " " + reportDirShellQuote(rel) +
		" && touch -t 203701010000 " + reportDirShellQuote(rel)
}

// reportGlobStale writes content to rel in dir with an mtime long before any command starts.
func reportGlobStale(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
}

func TestReportGlobMatch(t *testing.T) {
	t.Parallel()
	tests := []struct {
		pattern, name string
		want          bool
	}{
		{reportGlobGradle, "a/build/test-results/test/TEST-demo.CalcTest.xml", true},
		{reportGlobGradle, "build/test-results/TEST-x.xml", true},
		{reportGlobGradle, "a/b/build/test-results/x/y/TEST-x.xml", true},
		{reportGlobGradle, "a/build/test-results/test/report.xml", false},
		{reportGlobGradle, "a/build/reports/TEST-x.xml", false},
		{"*.json", "report.json", true},
		{"*.json", "sub/report.json", false},
		{"**", "any/thing", true},
		{"out/?.xml", "out/a.xml", true},
		{"out/?.xml", "out/ab.xml", false},
		{"out/**/x.xml", "out/x.xml", true},
		{"out/[", "out/[", false},
	}
	for _, tt := range tests {
		if got := globMatch(tt.pattern, tt.name); got != tt.want {
			t.Errorf("globMatch(%q, %q) = %v, want %v", tt.pattern, tt.name, got, tt.want)
		}
	}
}

func TestReportGlobJUnitFailureGivesClassDotMethodKey(t *testing.T) {
	t.Parallel()
	const rel = "a/build/test-results/test/TEST-demo.CalcTest.xml"
	src := reportGlobSource(t, "calc.xml", reportGlobCalcXML)
	o := reportGlobOpts(t, []string{reportGlobGradle}, reportGlobCopy(src, rel)+"; exit 1")
	r := Run(context.Background(), o)
	c := r.Commands[0]
	if r.Passed || c.Exit != 1 {
		t.Fatalf("result = %+v", r)
	}
	if c.Tests == nil {
		t.Fatalf("Tests is nil, note: %q", c.Note)
	}
	if got := c.Tests.FailedKeys(); !slices.Equal(got, []string{"demo.CalcTest.addsTwoNumbers"}) {
		t.Errorf("FailedKeys = %q, want [demo.CalcTest.addsTwoNumbers]", got)
	}
	if !slices.Equal(c.Tests.Files, []string{rel}) {
		t.Errorf("Files = %q, want [%s]", c.Tests.Files, rel)
	}
	out, ok := c.Tests.Output("demo.CalcTest.addsTwoNumbers")
	if !ok || !strings.Contains(out, "CalcTest.java:12") {
		t.Errorf("Output = %q, %v", out, ok)
	}
}

func TestReportGlobIgnoresFilesOlderThanTheCommand(t *testing.T) {
	t.Parallel()
	const stale = "old/build/test-results/test/TEST-demo.CalcTest.xml"
	const fresh = "new/build/test-results/test/TEST-demo.OtherTest.xml"
	src := reportGlobSource(t, "other.xml", strings.ReplaceAll(reportGlobCalcXML, "demo.CalcTest", "demo.OtherTest"))

	o := reportGlobOpts(t, []string{reportGlobGradle}, "true")
	reportGlobStale(t, o.Dir, stale, reportGlobCalcXML)
	r := Run(context.Background(), o)
	if c := r.Commands[0]; !r.Passed || c.Tests != nil {
		t.Fatalf("stale report was read: passed %v, Tests = %+v, note %q", r.Passed, c.Tests, c.Note)
	}

	o = reportGlobOpts(t, []string{reportGlobGradle}, reportGlobCopy(src, fresh))
	reportGlobStale(t, o.Dir, stale, reportGlobCalcXML)
	r = Run(context.Background(), o)
	c := r.Commands[0]
	if c.Tests == nil {
		t.Fatalf("Tests is nil, note: %q", c.Note)
	}
	if !slices.Equal(c.Tests.Files, []string{fresh}) {
		t.Errorf("Files = %q, want only [%s]", c.Tests.Files, fresh)
	}
	if got := c.Tests.FailedKeys(); !slices.Equal(got, []string{"demo.OtherTest.addsTwoNumbers"}) {
		t.Errorf("FailedKeys = %q", got)
	}
}

func TestReportGlobMergesWithReportDir(t *testing.T) {
	t.Parallel()
	const rel = "a/build/test-results/test/TEST-demo.CalcTest.xml"
	src := reportGlobSource(t, "calc.xml", reportGlobCalcXML)
	fx := reportDirShellQuote(reportDirFixture(t, "go-test.json"))
	o := reportGlobOpts(t, []string{reportGlobGradle},
		reportGlobCopy(src, rel)+` && cp `+fx+` "$MILL_TEST_REPORT_DIR/go-test.json"; exit 1`)
	r := Run(context.Background(), o)
	c := r.Commands[0]
	if c.Tests == nil {
		t.Fatalf("Tests is nil, note: %q", c.Note)
	}
	if !slices.Equal(c.Tests.Files, []string{"go-test.json", rel}) {
		t.Errorf("Files = %q, want go-test.json and %s", c.Tests.Files, rel)
	}
	keys := c.Tests.FailedKeys()
	if !slices.Contains(keys, "demo.CalcTest.addsTwoNumbers") || !slices.Contains(keys, "TestSub") {
		t.Errorf("FailedKeys = %q, want the JUnit and the go test failures", keys)
	}
}

func TestReportGlobMalformedFileIsANote(t *testing.T) {
	t.Parallel()
	const rel = "a/build/test-results/test/TEST-broken.xml"
	src := reportGlobSource(t, "broken.xml", "<testsuite><testcase")
	o := reportGlobOpts(t, []string{reportGlobGradle}, reportGlobCopy(src, rel))
	r := Run(context.Background(), o)
	c := r.Commands[0]
	if !r.Passed || !c.Passed() {
		t.Fatalf("malformed report failed the gate: %+v", r)
	}
	if c.Tests != nil {
		t.Errorf("Tests = %+v, want nil", c.Tests)
	}
	if !strings.Contains(c.Note, "report "+rel+":") || !strings.Contains(c.Note, "ignored") {
		t.Errorf("Note = %q, want one naming %s", c.Note, rel)
	}
}

func TestReportGlobReadsJSONAsGoTest(t *testing.T) {
	t.Parallel()
	const rel = "out/go-test.json"
	fx := reportDirShellQuote(reportDirFixture(t, "go-test.json"))
	o := reportGlobOpts(t, []string{"out/*.json"}, reportGlobCopy(fx, rel))
	r := Run(context.Background(), o)
	c := r.Commands[0]
	if c.Tests == nil {
		t.Fatalf("Tests is nil, note: %q", c.Note)
	}
	if !slices.Equal(c.Tests.Files, []string{rel}) || !slices.Contains(c.Tests.FailedKeys(), "TestSub") {
		t.Errorf("Files = %q, FailedKeys = %q", c.Tests.Files, c.Tests.FailedKeys())
	}
}

func TestReportGlobSkipsGitDirectory(t *testing.T) {
	t.Parallel()
	src := reportGlobSource(t, "calc.xml", reportGlobCalcXML)
	o := reportGlobOpts(t, []string{"**/TEST-*.xml"}, reportGlobCopy(src, ".git/TEST-demo.CalcTest.xml"))
	r := Run(context.Background(), o)
	if c := r.Commands[0]; c.Tests != nil {
		t.Errorf("report under .git was read: %+v", c.Tests)
	}
}
