package gate

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
)

// triageNarrowReport is a shell line writing a go test -json report in which TestA fails in
// example.com/a and TestB in example.com/b, then failing.
const triageNarrowReport = `printf -- '` +
	`{"Action":"fail","Package":"example.com/a","Test":"TestA","Elapsed":0}\n` +
	`{"Action":"fail","Package":"example.com/a","Elapsed":0}\n` +
	`{"Action":"fail","Package":"example.com/b","Test":"TestB","Elapsed":0}\n` +
	`{"Action":"fail","Package":"example.com/b","Elapsed":0}\n` +
	`' > "$MILL_TEST_REPORT_DIR/go.json"; echo ...; exit 1`

// triageNarrowRule returns a rerun rule whose command runs a fake go: a script that appends
// its arguments, prefixed with "base " on the starting point, to a file, then runs body.
// It returns the rule and the file.
func triageNarrowRule(t *testing.T, body string) (*config.RerunRule, string) {
	t.Helper()
	dir := t.TempDir()
	argv := filepath.Join(dir, "argv")
	script := filepath.Join(dir, "go.sh")
	src := "w=''; [ -e " + triageBaseMarker + " ] && w='base '\necho \"$w$*\" >> '" + argv + "'\n" + body + "\n"
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return &config.RerunRule{Cmd: "sh " + script + " test -run {tests} {args}"}, argv
}

// triageNarrowArgv returns the lines the fake go of triageNarrowRule wrote.
func triageNarrowArgv(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func TestTriageNarrowRerunPassingMarksTheGateCommandFlaky(t *testing.T) {
	t.Parallel()
	opts := triageReportCmd(t, triageNarrowReport)
	rule, argv := triageNarrowRule(t, "exit 0")
	var gotFlaky []string
	out, err := Check(context.Background(), Request{
		Options: opts,
		Triage: &Triage{Rerun: true, Narrow: rule, OnFlaky: func(flaky []string, _ map[string][]string, _ []FlakyRun) error {
			gotFlaky = flaky
			return nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := triageNarrowArgv(t, argv), []string{"test -run ^(TestA|TestB)$ example.com/a example.com/b"}; !slices.Equal(got, want) {
		t.Errorf("narrowed rerun ran with %q, want %q", got, want)
	}
	if n := triageRuns(t, opts); n != 1 {
		t.Errorf("the gate command ran %d times, want once (the rerun is narrowed)", n)
	}
	if out.Triage == nil || !out.Triage.Gate.Passed {
		t.Fatalf("triage = %+v, want a passing gate", out.Triage)
	}
	if !slices.Equal(gotFlaky, opts.Cmds) || !slices.Equal(out.Triage.Flaky, opts.Cmds) {
		t.Errorf("OnFlaky got %v, outcome flaky %v; want the gate command %v", gotFlaky, out.Triage.Flaky, opts.Cmds)
	}
	if got := out.Triage.Gate.Commands[0].Cmd; got != opts.Cmds[0] {
		t.Errorf("triaged gate command = %q, want %q", got, opts.Cmds[0])
	}
}

func TestTriageNarrowRerunAndBaseRunOnlyTheFailingTests(t *testing.T) {
	t.Parallel()
	opts := triageReportCmd(t, triageNarrowReport)
	rule, argv := triageNarrowRule(t, triageGoFail("TestA", "TestB"))
	base := &triageBase{t: t}
	out, err := Check(context.Background(), Request{
		Options: opts,
		Triage:  &Triage{Rerun: true, CheckBase: true, Narrow: rule, BaseDir: base.dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	narrow := "test -run ^(TestA|TestB)$ example.com/a example.com/b"
	if got, want := triageNarrowArgv(t, argv), []string{narrow, "base " + narrow}; !slices.Equal(got, want) {
		t.Errorf("narrowed runs = %q, want %q", got, want)
	}
	if n := triageRuns(t, opts); n != 1 {
		t.Errorf("the gate command ran %d times, want once", n)
	}
	tr := out.Triage
	if tr == nil || tr.Gate.Passed || !slices.Equal(tr.Failed, []int{0}) || len(tr.Flaky) != 0 {
		t.Fatalf("triage = %+v, want command 0 failed and not flaky", tr)
	}
	if got := tr.Gate.Commands[0].Cmd; got != opts.Cmds[0] {
		t.Errorf("triaged gate command = %q, want %q", got, opts.Cmds[0])
	}
	if len(tr.Base.Commands) != 1 || tr.Base.Commands[0].Cmd != opts.Cmds[0] {
		t.Errorf("base commands = %+v, want the gate command %q", tr.Base.Commands, opts.Cmds[0])
	}
	want := TestComparison{Head: []string{"TestA", "TestB"}, Base: []string{"TestA", "TestB"},
		HeadOnly: []string{}, BaseOnly: []string{}, Shared: []string{"TestA", "TestB"}}
	if got := tr.TestComparisons[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("go tests = %+v, want %+v", got, want)
	}
}

func TestTriageNarrowFallsBackToTheWholeCommand(t *testing.T) {
	t.Parallel()
	pkgFail := `printf -- '{"Action":"fail","Package":"example.com/a","Elapsed":0}\n' > "$MILL_TEST_REPORT_DIR/go.json"; exit 1`
	for _, tc := range []struct {
		name   string
		body   string
		noRule bool
	}{
		{"no rerun rule", `[ "$n" -ge 2 ] || { ` + triageNarrowReport + `; }`, true},
		{"a package failure", `[ "$n" -ge 2 ] || { ` + pkgFail + `; }`, false},
		{"no readable report", `[ "$n" -ge 2 ] || { echo boom; exit 1; }`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := triageReportCmd(t, tc.body)
			rule, argv := triageNarrowRule(t, "exit 0")
			if tc.noRule {
				rule = nil
			}
			out, err := Check(context.Background(), Request{Options: opts, Triage: &Triage{Rerun: true, Narrow: rule}})
			if err != nil {
				t.Fatal(err)
			}
			if got := triageNarrowArgv(t, argv); len(got) != 0 {
				t.Errorf("narrowed command ran with %q, want the whole command", got)
			}
			if n := triageRuns(t, opts); n != 2 {
				t.Errorf("the gate command ran %d times, want twice", n)
			}
			if out.Triage == nil || !out.Triage.Gate.Passed || !slices.Equal(out.Triage.Flaky, opts.Cmds) {
				t.Errorf("triage = %+v, want the whole command flaky", out.Triage)
			}
		})
	}
}
