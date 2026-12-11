package gate

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// triageFlakyReport is a shell line writing content as the report file name, then failing.
func triageFlakyReport(name, content string) string {
	return "printf '%s' '" + content + "' > \"$MILL_TEST_REPORT_DIR/" + name + "\"; echo first; exit 1"
}

func TestTriageFlakyCommandNamesTheTestsOfItsFirstRun(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		first string // the first run; the re-run prints "second" and passes
		tests []string
		cases []string // FlakyRun.Failed, as package/name
		tail  string   // in the first run's tail
	}{
		{name: "go test text", first: triageGoFail("TestB", "TestA"),
			tests: []string{"TestA", "TestB"}, cases: []string{"/TestA", "/TestB"}, tail: "--- FAIL: TestA"},
		{name: "go test -json report", first: triageReportFail(triageReportReport, "TestA"),
			tests: []string{"TestA"}, cases: []string{"example.com/pkg/TestA"}, tail: "..."},
		{name: "JUnit report",
			first: triageFlakyReport("junit.xml", `<testsuite name="s"><testcase classname="a.B" name="works"><failure message="no"/></testcase></testsuite>`),
			tests: []string{"a.B.works"}, cases: []string{"a.B/a.B.works"}, tail: "first"},
		{name: "a package failure next to a test", first: triageFlakyReport("go.json",
			`{"Action":"fail","Package":"p/a","Test":"TestA"}`+"\n"+`{"Action":"fail","Package":"p/a"}`+"\n"+`{"Action":"fail","Package":"p/b"}`+"\n"),
			tests: []string{"TestA"}, cases: []string{"p/a/TestA"}, tail: "first"},
		{name: "only a package failure", first: triageGoFail(), tail: "FAIL\texample.com/pkg"},
		{name: "no test name", first: "echo broken; exit 1", tail: "broken"},
		{name: "unreadable log", first: "rm \"$(dirname \"$MILL_TEST_REPORT_DIR\")\"/gate-1.log; " + triageGoFail("TestA")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := triageReportCmd(t, `if [ "$n" = 1 ]; then `+tc.first+`; fi; echo second`)
			var got []FlakyRun
			var gotTests map[string][]string
			out, err := Check(context.Background(), Request{
				Options: opts,
				Triage: &Triage{Rerun: true, OnFlaky: func(_ []string, tests map[string][]string, runs []FlakyRun) error {
					gotTests, got = tests, runs
					return nil
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			tr := out.Triage
			if !tr.Gate.Passed || !slices.Equal(tr.Flaky, opts.Cmds) {
				t.Fatalf("triage = %+v, want a pass with a flaky command", tr)
			}
			var want map[string][]string
			if tc.tests != nil {
				want = map[string][]string{opts.Cmds[0]: tc.tests}
			}
			if !reflect.DeepEqual(tr.FlakyTests, want) || !reflect.DeepEqual(gotTests, want) {
				t.Errorf("flaky tests = %v, OnFlaky got %v; want %v", tr.FlakyTests, gotTests, want)
			}
			if len(tr.FlakyRuns) != 1 || !reflect.DeepEqual(got, tr.FlakyRuns) {
				t.Fatalf("flaky runs = %+v, OnFlaky got %+v; want the same one", tr.FlakyRuns, got)
			}
			r := tr.FlakyRuns[0]
			if r.Cmd != opts.Cmds[0] || !slices.Equal(r.Tests, tc.tests) {
				t.Errorf("flaky run = %+v, want tests %v", r, tc.tests)
			}
			var cases []string
			for _, c := range r.Failed {
				cases = append(cases, c.Package+"/"+c.Name)
			}
			if !slices.Equal(cases, tc.cases) {
				t.Errorf("failed cases = %q, want %q", cases, tc.cases)
			}
			if want := filepath.Join(opts.LogDir, "gate-1.log"); r.LogPath != want {
				t.Errorf("log = %s, want the first run's %s", r.LogPath, want)
			}
			if !strings.Contains(r.Tail, tc.tail) || strings.Contains(r.Tail, "second") {
				t.Errorf("tail = %q, want the first run's with %q", r.Tail, tc.tail)
			}
		})
	}
}

func TestTriageFlakyDisjointRunsKeepTheFirstRun(t *testing.T) {
	t.Parallel()
	opts := triageReportCmd(t, `case $n in
1) `+triageGoFail("TestA")+`;;
2) `+triageGoFail("TestB")+`;;
esac`)
	out, err := Check(context.Background(), Request{Options: opts, Triage: &Triage{Rerun: true}})
	if err != nil {
		t.Fatal(err)
	}
	runs := out.Triage.FlakyRuns
	if len(runs) != 1 || !slices.Equal(runs[0].Tests, []string{"TestA", "TestB"}) {
		t.Fatalf("flaky runs = %+v, want one with TestA and TestB", runs)
	}
	if runs[0].LogPath != out.Result.Commands[0].LogPath || runs[0].Tail != out.Result.Commands[0].Tail {
		t.Errorf("flaky run = %+v, want the log and tail of the first run %+v", runs[0], out.Result.Commands[0])
	}
}

func TestTriageCommandFailingTwiceIsNotFlaky(t *testing.T) {
	t.Parallel()
	opts := triageReportCmd(t, triageGoFail("TestA"))
	out, err := Check(context.Background(), Request{Options: opts, Triage: &Triage{Rerun: true}})
	if err != nil {
		t.Fatal(err)
	}
	if tr := out.Triage; tr.Gate.Passed || tr.Flaky != nil || tr.FlakyTests != nil || tr.FlakyRuns != nil {
		t.Errorf("triage = %+v, want a failure and nothing flaky", tr)
	}
}

func TestTriageFlakyTaskCheckAndFlakyCheckCmdKeepBothRuns(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		checkCmdFail string
		want         []string // the flaky tests of check_cmd
	}{
		{"both named", triageGoFail("TestCmd"), []string{"TestCmd"}},
		{"check_cmd unnamed", "exit 1", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			check := triageCmd(t, `[ "$n" -ge 2 ] || { `+triageGoFail("TestCheck")+`; }`).Cmds[0]
			checkCmd := triageCmd(t, `[ "$n" -ge 2 ] || { `+tc.checkCmdFail+`; }`).Cmds[0]
			o := narrowOpts(t, checkCmd, check)
			out, err := Check(context.Background(), Request{Options: o, Triage: &Triage{Rerun: true}})
			if err != nil {
				t.Fatal(err)
			}
			tr := out.Triage
			if !tr.Gate.Passed || !slices.Equal(tr.Flaky, []string{check, checkCmd}) {
				t.Fatalf("triage = %+v, want a pass with both commands flaky", tr)
			}
			want := map[string][]string{check: {"TestCheck"}}
			if tc.want != nil {
				want[checkCmd] = tc.want
			}
			if !reflect.DeepEqual(tr.FlakyTests, want) {
				t.Errorf("flaky tests = %v, want %v", tr.FlakyTests, want)
			}
			if len(tr.FlakyRuns) != 2 {
				t.Fatalf("flaky runs = %+v, want two", tr.FlakyRuns)
			}
			for i, w := range []FlakyRun{
				{Cmd: check, Tests: []string{"TestCheck"}, LogPath: filepath.Join(o.LogDir, "gate-2.log")},
				{Cmd: checkCmd, Tests: tc.want, LogPath: filepath.Join(o.LogDir, "gate-1.log")},
			} {
				if r := tr.FlakyRuns[i]; r.Cmd != w.Cmd || !slices.Equal(r.Tests, w.Tests) || r.LogPath != w.LogPath {
					t.Errorf("flaky run %d = %+v, want %+v", i, r, w)
				}
			}
		})
	}
}

func TestFlakyEventRunsCapTheTail(t *testing.T) {
	t.Parallel()
	var lines []string
	for i := range 30 {
		lines = append(lines, fmt.Sprintf("line%d", i))
	}
	got := FlakyEventRuns([]FlakyRun{{Cmd: "c", LogPath: "/l", Tail: strings.Join(lines, "\n")}})
	if len(got) != 1 || got[0].Command != "c" || got[0].Log != "/l" || got[0].Tail != strings.Join(lines[10:], "\n") {
		t.Errorf("event runs = %+v, want the last 20 lines", got)
	}
}
