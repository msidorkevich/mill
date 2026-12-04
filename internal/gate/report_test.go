package gate

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const reportFixtures = "testdata/reports"

// reportDir returns a temporary directory holding copies of the named fixtures.
func reportDir(t *testing.T, fixtures ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, f := range fixtures {
		b, err := os.ReadFile(filepath.Join(reportFixtures, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// reportFind returns the case with the given package and name.
func reportFind(t *testing.T, cases []TestCase, pkg, name string) TestCase {
	t.Helper()
	for _, c := range cases {
		if c.Package == pkg && c.Name == name {
			return c
		}
	}
	t.Fatalf("no test case %q in package %q among %+v", name, pkg, cases)
	return TestCase{}
}

// reportNames returns "package name" for each case, in order.
func reportNames(cases []TestCase) []string {
	var out []string
	for _, c := range cases {
		out = append(out, c.Package+" "+c.Name)
	}
	return out
}

func reportContains(t *testing.T, what, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("%s does not contain %q:\n%s", what, w, got)
		}
	}
}

func TestReadReportsGoTestJSON(t *testing.T) {
	t.Parallel()
	rep, notes := ReadReports(reportDir(t, "go-test.json"))
	if rep == nil {
		t.Fatalf("report is nil, notes: %v", notes)
	}
	if len(notes) != 0 {
		t.Errorf("notes = %v, want none", notes)
	}
	if !slices.Equal(rep.Files, []string{"go-test.json"}) {
		t.Errorf("Files = %v", rep.Files)
	}
	wantFailed := []string{
		"example.com/demo/boot ",
		"example.com/demo/calc TestSub",
		"example.com/demo/calc TestDiv/by_zero",
		"example.com/demo/calc TestDiv",
		"example.com/demo/parser TestParseNil",
	}
	if got := reportNames(rep.Failed); !slices.Equal(got, wantFailed) {
		t.Errorf("Failed = %q, want %q", got, wantFailed)
	}
	sub := reportFind(t, rep.Failed, "example.com/demo/calc", "TestSub")
	reportContains(t, "TestSub output", sub.Output, "checking sub", "Sub(3, 1) = 3, want 2", "--- FAIL: TestSub")
	div := reportFind(t, rep.Failed, "example.com/demo/calc", "TestDiv/by_zero")
	reportContains(t, "subtest output", div.Output, "Div(1, 0) did not return an error")
	if strings.Contains(div.Output, "by_one") {
		t.Errorf("subtest output contains another subtest's output:\n%s", div.Output)
	}
	nilMap := reportFind(t, rep.Failed, "example.com/demo/parser", "TestParseNil")
	reportContains(t, "panicking test output", nilMap.Output, "panic: assignment to entry in nil map", "parser_test.go:9")
	boot := reportFind(t, rep.Failed, "example.com/demo/boot", "")
	reportContains(t, "package panic output", boot.Output, "panic: boot: config file missing", "boot.init()", "FAIL\texample.com/demo/boot")

	if got := reportNames(rep.Skipped); !slices.Equal(got, []string{"example.com/demo/calc TestSlow"}) {
		t.Errorf("Skipped = %q", got)
	}
	reportContains(t, "skip output", rep.Skipped[0].Output, "slow test; set CALC_SLOW=1 to run")
}

func TestReportFailedKeysMatchGoTestFailuresOnRecordedText(t *testing.T) {
	t.Parallel()
	rep, notes := ReadReports(reportDir(t, "go-test.json"))
	if rep == nil {
		t.Fatalf("report is nil, notes: %v", notes)
	}
	text, err := os.ReadFile(filepath.Join(reportFixtures, "go-test.txt"))
	if err != nil {
		t.Fatal(err)
	}
	want, ok := GoTestFailures(string(text))
	if !ok {
		t.Fatal("GoTestFailures found no failures in the recorded text output")
	}
	got := rep.FailedKeys()
	if !slices.Equal(got, want) {
		t.Errorf("FailedKeys = %q, GoTestFailures = %q", got, want)
	}
	if !slices.Contains(got, "pkg:example.com/demo/boot") {
		t.Errorf("FailedKeys = %q, want the package failure as pkg:example.com/demo/boot", got)
	}
}

func TestReportOutputByKey(t *testing.T) {
	t.Parallel()
	rep, _ := ReadReports(reportDir(t, "go-test.json"))
	if rep == nil {
		t.Fatal("report is nil")
	}
	out, ok := rep.Output("pkg:example.com/demo/boot")
	if !ok {
		t.Fatal("no output for pkg:example.com/demo/boot")
	}
	reportContains(t, "package output", out, "panic: boot: config file missing")
	out, ok = rep.Output("TestDiv/by_zero")
	if !ok {
		t.Fatal("no output for TestDiv/by_zero")
	}
	reportContains(t, "subtest output", out, "Div(1, 0) did not return an error")
	if _, ok := rep.Output("TestAdd"); ok {
		t.Error("Output found a passing test")
	}
	if _, ok := rep.Output("TestSlow"); ok {
		t.Error("Output found a skipped test")
	}
}

func TestReadReportsGotestsumJUnit(t *testing.T) {
	t.Parallel()
	rep, notes := ReadReports(reportDir(t, "junit.xml"))
	if rep == nil {
		t.Fatalf("report is nil, notes: %v", notes)
	}
	if len(notes) != 0 {
		t.Errorf("notes = %v, want none", notes)
	}
	if got := reportNames(rep.Failed); !slices.Equal(got, []string{"example.com/demo/calc TestSub"}) {
		t.Errorf("Failed = %q", got)
	}
	reportContains(t, "failure output", rep.Failed[0].Output, "Failed", "Sub(3, 1) = 3, want 2")
	if got := reportNames(rep.Skipped); !slices.Equal(got, []string{"example.com/demo/calc TestSlow"}) {
		t.Errorf("Skipped = %q", got)
	}
	reportContains(t, "skip output", rep.Skipped[0].Output, "slow test; set CALC_SLOW=1 to run")
	if got := rep.FailedKeys(); !slices.Equal(got, []string{"TestSub"}) {
		t.Errorf("FailedKeys = %q", got)
	}
}

func TestReadReportsGradleJUnit(t *testing.T) {
	t.Parallel()
	const file = "TEST-com.example.FooTest.xml"
	rep, notes := ReadReports(reportDir(t, file))
	if rep == nil {
		t.Fatalf("report is nil, notes: %v", notes)
	}
	if len(notes) != 0 {
		t.Errorf("notes = %v, want none", notes)
	}
	if !slices.Equal(rep.Files, []string{file}) {
		t.Errorf("Files = %v", rep.Files)
	}
	wantFailed := []string{"com.example.FooTest com.example.FooTest.dividesByZero", "com.example.FooTest com.example.FooTest.loadsConfig"}
	if got := reportNames(rep.Failed); !slices.Equal(got, wantFailed) {
		t.Errorf("Failed = %q, want %q", got, wantFailed)
	}
	reportContains(t, "failure output", rep.Failed[0].Output,
		"expected: <ArithmeticException> but was: <nothing>", "FooTest.java:27", "dividing 1 by 0")
	reportContains(t, "error output", rep.Failed[1].Output, "FileNotFoundException: config.yml", "FooTest.java:41")
	if got := reportNames(rep.Skipped); !slices.Equal(got, []string{"com.example.FooTest com.example.FooTest.slowPath"}) {
		t.Errorf("Skipped = %q", got)
	}
	wantKeys := []string{"com.example.FooTest.dividesByZero", "com.example.FooTest.loadsConfig"}
	if got := rep.FailedKeys(); !slices.Equal(got, wantKeys) {
		t.Errorf("FailedKeys = %q, want %q", got, wantKeys)
	}
	reportContains(t, "skip output", rep.Skipped[0].Output, "slow tests disabled")
}

func TestReadReportsNotesUnusableFiles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		file string
		want string
	}{
		{"empty.json", "report empty.json: empty file; ignored"},
		{"malformed.json", "report malformed.json: line 3: "},
		{"malformed.xml", "report malformed.xml: XML syntax error"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			t.Parallel()
			rep, notes := ReadReports(reportDir(t, tc.file))
			if rep != nil {
				t.Errorf("report = %+v, want nil", rep)
			}
			if len(notes) != 1 || !strings.HasPrefix(notes[0], tc.want) || !strings.HasSuffix(notes[0], "; ignored") {
				t.Errorf("notes = %q, want one note starting with %q and ending in \"; ignored\"", notes, tc.want)
			}
		})
	}
}

func TestReadReportsNilForDirWithoutReports(t *testing.T) {
	t.Parallel()
	t.Run("empty dir", func(t *testing.T) {
		t.Parallel()
		rep, notes := ReadReports(t.TempDir())
		if rep != nil || len(notes) != 0 {
			t.Errorf("ReadReports = %+v, %q; want nil, no notes", rep, notes)
		}
	})
	t.Run("only unusable files", func(t *testing.T) {
		t.Parallel()
		dir := reportDir(t, "empty.json", "malformed.json", "malformed.xml", "go-test.txt")
		if err := os.Mkdir(filepath.Join(dir, "nested.json"), 0o755); err != nil {
			t.Fatal(err)
		}
		rep, notes := ReadReports(dir)
		if rep != nil {
			t.Errorf("report = %+v, want nil", rep)
		}
		want := []string{"report empty.json", "report malformed.json", "report malformed.xml"}
		if len(notes) != len(want) {
			t.Fatalf("notes = %q, want one for each of %q", notes, want)
		}
		for i, w := range want {
			if !strings.HasPrefix(notes[i], w+":") {
				t.Errorf("note %d = %q, want it to name %s", i, notes[i], w)
			}
		}
	})
	t.Run("missing dir", func(t *testing.T) {
		t.Parallel()
		rep, notes := ReadReports(filepath.Join(t.TempDir(), "missing"))
		if rep != nil || len(notes) != 1 {
			t.Errorf("ReadReports = %+v, %q; want nil and one note", rep, notes)
		}
	})
}

func TestReadReportsCombinesFilesAndNotesBadOnes(t *testing.T) {
	t.Parallel()
	rep, notes := ReadReports(reportFixtures)
	if rep == nil {
		t.Fatalf("report is nil, notes: %v", notes)
	}
	wantFiles := []string{"TEST-com.example.FooTest.xml", "go-test-build-fail.json", "go-test.json", "junit.xml"}
	if !slices.Equal(rep.Files, wantFiles) {
		t.Errorf("Files = %q, want %q", rep.Files, wantFiles)
	}
	// The last +1 is the package build failure in go-test-build-fail.json.
	if len(rep.Failed) != 2+5+1+1 || len(rep.Skipped) != 3 {
		t.Errorf("got %d failed and %d skipped, want 9 and 3", len(rep.Failed), len(rep.Skipped))
	}
	if len(notes) != 3 {
		t.Errorf("notes = %q, want one each for empty.json, malformed.json and malformed.xml", notes)
	}
}

func TestReadReportsCapsOutputAndLists(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var b strings.Builder
	n := reportMaxCases + 5
	for i := range n {
		name := fmt.Sprintf("TestCase%03d", i)
		fmt.Fprintf(&b, `{"Action":"run","Package":"x/p","Test":%q}`+"\n", name)
		fmt.Fprintf(&b, `{"Action":"skip","Package":"x/p","Test":%q}`+"\n", name+"Skip")
		fmt.Fprintf(&b, `{"Action":"fail","Package":"x/p","Test":%q}`+"\n", name)
	}
	long := strings.Repeat("é", reportMaxOutput) + "the end\n" // multi-byte runes, longer than the cap
	if err := os.WriteFile(filepath.Join(dir, "big.json"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	// a.json sorts before big.json, so its long test is within the kept entries.
	first := `{"Action":"output","Package":"x/a","Test":"TestLong","Output":` + fmt.Sprintf("%q", "start\n"+long) + "}\n" +
		`{"Action":"fail","Package":"x/a","Test":"TestLong"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "a.json"), []byte(first), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, notes := ReadReports(dir)
	if rep == nil {
		t.Fatalf("report is nil, notes: %v", notes)
	}
	if len(rep.Failed) != reportMaxCases || len(rep.Skipped) != reportMaxCases {
		t.Errorf("got %d failed and %d skipped, want %d each", len(rep.Failed), len(rep.Skipped), reportMaxCases)
	}
	out, ok := rep.Output("TestLong")
	if !ok {
		t.Fatal("no output for TestLong")
	}
	if len(out) > reportMaxOutput || !strings.HasSuffix(out, "the end\n") || strings.Contains(out, "start") {
		t.Errorf("output of TestLong is %d bytes, ends %q; want at most %d bytes keeping the end",
			len(out), out[max(0, len(out)-10):], reportMaxOutput)
	}
	if !strings.HasPrefix(out, "é") {
		t.Errorf("output of TestLong does not start at a rune boundary: %q", out[:4])
	}
	wantNotes := []string{
		fmt.Sprintf("report: %d failed tests, only the first %d kept", n+1, reportMaxCases),
		fmt.Sprintf("report: output of 1 failed tests cut to the last %d bytes", reportMaxOutput),
		fmt.Sprintf("report: %d skipped tests, only the first %d kept", n, reportMaxCases),
	}
	if !slices.Equal(notes, wantNotes) {
		t.Errorf("notes = %q, want %q", notes, wantNotes)
	}
}
