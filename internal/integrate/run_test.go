package integrate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/testenv"
)

// runEnv is a throwaway worktree and a directory of fake commands for the gate.
type runEnv struct {
	repo  string
	wt    *Worktree
	bin   string // put first on the gate's PATH
	state string // where fake commands keep markers
}

func newRunEnv(t *testing.T) *runEnv {
	t.Helper()
	repo, head := newRepo(t)
	wt, err := Add(context.Background(), repo, t.TempDir(), "run-", head, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := wt.Remove(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return &runEnv{repo: repo, wt: wt, bin: t.TempDir(), state: t.TempDir()}
}

// command writes a fake command name running body (/bin/sh); $STATE is e.state.
func (e *runEnv) command(t *testing.T, name, body string) {
	t.Helper()
	script := "#!/bin/sh\nSTATE=" + testenv.Quote(e.state) + "\n" + body + "\n"
	testenv.WriteExecutable(t, filepath.Join(e.bin, name), []byte(script))
}

// request is a gate request running cmds in the worktree, with millisecond reap intervals.
func (e *runEnv) request(t *testing.T, cmds ...string) gate.Request {
	return gate.Request{Options: gate.Options{
		Host: host.NewExec(), Dir: e.wt.Dir(), Cmds: cmds, LogDir: t.TempDir(),
		Env:     []string{"PATH=" + e.bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + e.state},
		Timeout: time.Minute, Label: "integrate test",
		ReapGrace: time.Millisecond, ReapPoll: time.Millisecond,
	}}
}

// removeAndCheck removes the worktree and checks it is gone.
func (e *runEnv) removeAndCheck(t *testing.T) {
	t.Helper()
	if err := e.wt.Remove(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertRemoved(t, e.repo, e.wt.Dir())
}

// goTestFail prints a go test failure of test and exits 1.
func goTestFail(test string) string {
	return "echo '--- FAIL: " + test + " (0.00s)'; echo FAIL; printf 'FAIL\\texample.com/p\\t0.01s\\n'; exit 1"
}

// readLines returns the lines of path.
func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

func TestRunPassesAndWorktreeIsRemovedAfterSuccess(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.command(t, "green", `echo "$0" >> "$STATE/runs"; exit 0`)
	out, err := Run(context.Background(), e.request(t, "green"), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Result.Passed || out.Rerun.Commands != nil {
		t.Fatalf("outcome = %+v, want a pass without a re-run", out)
	}
	if n := len(readLines(t, filepath.Join(e.state, "runs"))); n != 1 {
		t.Fatalf("green ran %d times, want 1", n)
	}
	e.removeAndCheck(t)
}

func TestRunReportsRedCommandWithoutRerun(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.command(t, "red", `echo run >> "$STATE/runs"; echo broken; exit 3`)
	out, err := Run(context.Background(), e.request(t, "red"), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.Result.Passed || len(out.Result.Commands) != 1 || out.Result.Commands[0].Exit != 3 {
		t.Fatalf("result = %+v, want red with exit 3", out.Result)
	}
	if out.Rerun.Commands != nil {
		t.Fatalf("rerun = %+v, want none when rerun is off", out.Rerun)
	}
	if n := len(readLines(t, filepath.Join(e.state, "runs"))); n != 1 {
		t.Fatalf("red ran %d times, want 1", n)
	}
	e.removeAndCheck(t)
}

func TestRunRerunPassesFlakyCommand(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.command(t, "green", `echo run >> "$STATE/green"; exit 0`)
	e.command(t, "flaky", `echo run >> "$STATE/flaky"; if [ ! -f "$STATE/ran" ]; then touch "$STATE/ran"; exit 1; fi; exit 0`)
	req := e.request(t, "green", "flaky")
	var records int
	req.Record = func(context.Context, gate.Result) error { records++; return nil }
	out, err := Run(context.Background(), req, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.Result.Passed {
		t.Fatalf("first run = %+v, want red", out.Result)
	}
	if !out.Rerun.Passed || out.Rerun.Undecided != "" || !slices.Equal(out.Rerun.Commands, []string{"flaky"}) {
		t.Fatalf("rerun = %+v, want flaky passing on re-run", out.Rerun)
	}
	if n, names := out.Rerun.FlakyTests(); n != 1 || !slices.Equal(names, []string{"flaky"}) {
		t.Fatalf("flaky tests = %d %v, want the command flaky", n, names)
	}
	if n := len(readLines(t, filepath.Join(e.state, "green"))); n != 1 {
		t.Fatalf("green ran %d times, want 1 (only failing commands re-run)", n)
	}
	if n := len(readLines(t, filepath.Join(e.state, "flaky"))); n != 2 {
		t.Fatalf("flaky ran %d times, want 2", n)
	}
	if records != 2 {
		t.Fatalf("Record called %d times, want 2 (run and re-run)", records)
	}
	e.removeAndCheck(t)
}

func TestRunRerunReportsRepeatedFailure(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.command(t, "red", `echo run >> "$STATE/runs"; exit 1`)
	out, err := Run(context.Background(), e.request(t, "red"), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.Result.Passed || out.Rerun.Passed || out.Rerun.Undecided != "" || !slices.Equal(out.Rerun.Commands, []string{"red"}) {
		t.Fatalf("outcome = %+v, want red twice", out)
	}
	if n := len(readLines(t, filepath.Join(e.state, "runs"))); n != 2 {
		t.Fatalf("red ran %d times, want 2", n)
	}
	e.removeAndCheck(t)
}

// goRerunRule is a rerun rule narrowing a plain go test command to its failing tests.
var goRerunRule = &config.RerunRule{
	Match:  `^go test (?P<args>.*)$`,
	Except: `(^|\s)--?(run|args)(=|\s|$)|[;&|<>` + "`" + `$()'"\\]`,
	Cmd:    "go test -run {tests} {args}",
}

func TestRerunNarrowsToFailingTestsWithRule(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.command(t, "go", `echo "$*" >> "$STATE/args"; if [ ! -f "$STATE/ran" ]; then touch "$STATE/ran"; `+goTestFail("TestFlaky/sub")+`; fi; exit 0`)
	out, err := Run(context.Background(), e.request(t, "go test -count=1 ./..."), true, goRerunRule)
	if err != nil {
		t.Fatal(err)
	}
	if out.Result.Passed || !out.Rerun.Passed {
		t.Fatalf("outcome = %+v, want red then green on re-run", out)
	}
	want := []string{"test -count=1 ./...", "test -run ^(TestFlaky)$ -count=1 ./..."}
	if got := readLines(t, filepath.Join(e.state, "args")); !slices.Equal(got, want) {
		t.Fatalf("go runs = %q, want %q", got, want)
	}
	if n, names := out.Rerun.FlakyTests(); n != 1 || !slices.Equal(names, []string{"TestFlaky/sub"}) {
		t.Fatalf("flaky tests = %d %v, want TestFlaky/sub", n, names)
	}
	if got := out.Rerun.Tests["go test -count=1 ./..."]; !slices.Equal(got, []string{"TestFlaky/sub"}) {
		t.Fatalf("tests = %v, want TestFlaky/sub for the command", out.Rerun.Tests)
	}
	e.removeAndCheck(t)
}

func TestRerunRepeatsWholeCommandWithoutRule(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.command(t, "go", `echo "$*" >> "$STATE/args"; if [ ! -f "$STATE/ran" ]; then touch "$STATE/ran"; `+goTestFail("TestFlaky")+`; fi; exit 0`)
	out, err := Run(context.Background(), e.request(t, "go test -count=1 ./..."), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.Result.Passed || !out.Rerun.Passed {
		t.Fatalf("outcome = %+v, want red then green on re-run", out)
	}
	want := []string{"test -count=1 ./...", "test -count=1 ./..."}
	if got := readLines(t, filepath.Join(e.state, "args")); !slices.Equal(got, want) {
		t.Fatalf("go runs = %q, want %q", got, want)
	}
	e.removeAndCheck(t)
}

func TestRerunRepeatsWholeCommandWhenPackageFails(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.command(t, "go", `echo "$*" >> "$STATE/args"; if [ ! -f "$STATE/ran" ]; then touch "$STATE/ran"; echo '--- FAIL: TestA (0.00s)'; printf 'FAIL\texample.com/a\t0.01s\nFAIL\texample.com/b [build failed]\n'; exit 1; fi; exit 0`)
	out, err := Run(context.Background(), e.request(t, "go test -count=1 ./..."), true, goRerunRule)
	if err != nil {
		t.Fatal(err)
	}
	if out.Result.Passed || !out.Rerun.Passed {
		t.Fatalf("outcome = %+v, want red then green on re-run", out)
	}
	want := []string{"test -count=1 ./...", "test -count=1 ./..."}
	if got := readLines(t, filepath.Join(e.state, "args")); !slices.Equal(got, want) {
		t.Fatalf("go runs = %q, want %q", got, want)
	}
	if got := out.Rerun.Tests["go test -count=1 ./..."]; !slices.Equal(got, []string{"TestA", "pkg:example.com/b"}) {
		t.Fatalf("tests = %v, want TestA and the failed package", out.Rerun.Tests)
	}
	e.removeAndCheck(t)
}

func TestRunErrorLeavesWorktreeRemovable(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.command(t, "green", `exit 0`)
	req := e.request(t, "green")
	boom := errors.New("record failed")
	req.Record = func(context.Context, gate.Result) error { return boom }
	if _, err := Run(context.Background(), req, true, nil); !errors.Is(err, boom) {
		t.Fatalf("Run error = %v, want %v", err, boom)
	}
	e.removeAndCheck(t)
}

func TestRunCancelledMidRunLeavesWorktreeRemovable(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.command(t, "hang", `touch "$STATE/started"; `+testenv.WaitForFileScript(e.state, "never")+`; exit 1`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		out Outcome
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := Run(ctx, e.request(t, "hang"), true, nil)
		done <- result{out, err}
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(e.state, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the gate command never started")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	var r result
	select {
	case r = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after the context was cancelled")
	}
	if r.err != nil {
		t.Fatal(r.err)
	}
	if r.out.Result.Passed || r.out.Rerun.Passed || r.out.Rerun.Commands != nil {
		t.Fatalf("outcome = %+v, want a failed run and no re-run", r.out)
	}
	e.removeAndCheck(t)
}

func TestRerunRuleLeavesUnmatchedCommandsWhole(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		cmd   string
		tests []string
		want  string
	}{
		{"go test ./...", []string{"TestA/x", "TestB", "TestA"}, "go test -run '^(TestA|TestB)$' ./..."},
		{"go test -run X ./...", []string{"TestA"}, "go test -run X ./..."},
		{"go test ./... | tee log", []string{"TestA"}, "go test ./... | tee log"},
		{"go test ./...", []string{"TestA", "pkg:example.com/p"}, "go test ./..."},
		{"make test", []string{"TestA"}, "make test"},
	} {
		if got := narrowed(goRerunRule, tc.cmd, tc.tests); got != tc.want {
			t.Errorf("narrowed(%q, %v) = %q, want %q", tc.cmd, tc.tests, got, tc.want)
		}
	}
	quoted := &config.RerunRule{Match: goRerunRule.Match, Cmd: "go test -run '{tests}' {args}"}
	if got, want := narrowed(quoted, "go test ./p", []string{"TestA"}), "go test -run '^(TestA)$' ./p"; got != want {
		t.Errorf("narrowed with a quoted placeholder = %q, want %q", got, want)
	}
}

func TestCannotRunReportsNoCommandsAndInterruptedOnes(t *testing.T) {
	t.Parallel()
	if err := CannotRun(gate.Result{Reason: "no checks"}); err == nil || err.Error() != "no checks" {
		t.Fatalf("CannotRun(no commands) = %v", err)
	}
	g := gate.Result{Commands: []gate.CmdResult{{Cmd: "a", Exit: 1}, {Cmd: "b", Exit: -1, Error: "interrupted"}}}
	if err := CannotRun(g); err == nil || err.Error() != "b: interrupted" {
		t.Fatalf("CannotRun(interrupted) = %v", err)
	}
	if err := CannotRun(gate.Result{Commands: []gate.CmdResult{{Cmd: "a", Exit: 1}}}); err != nil {
		t.Fatalf("CannotRun(red) = %v, want nil", err)
	}
}

func TestRerunNarrowsToFailingTestsFromJUnitReports(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	junit := `<testsuite><testcase classname="com.x.FooTest" name="bar()"><failure message="boom">boom</failure></testcase></testsuite>`
	e.command(t, "gradle", `echo "$*" >> "$STATE/args"; if [ ! -f "$STATE/ran" ]; then touch "$STATE/ran"; echo '`+junit+`' > "$MILL_TEST_REPORT_DIR/TEST-com.x.FooTest.xml"; echo 'BUILD FAILED'; exit 1; fi; exit 0`)
	rule := &config.RerunRule{
		Match: `^gradle (?P<args>.*)$`,
		Cmd:   "gradle {tests} {args}",
		Test:  "--tests '{test}'",
	}
	out, err := Run(context.Background(), e.request(t, "gradle test"), true, rule)
	if err != nil {
		t.Fatal(err)
	}
	if out.Result.Passed || !out.Rerun.Passed {
		t.Fatalf("outcome = %+v, want red then green on re-run", out)
	}
	runs := readLines(t, filepath.Join(e.state, "args"))
	if len(runs) != 2 || runs[0] != "test" || !strings.Contains(runs[1], "--tests com.x.FooTest.bar") {
		t.Fatalf("gradle runs = %q, want the re-run narrowed to com.x.FooTest.bar", runs)
	}
	if got := out.Rerun.Tests["gradle test"]; !slices.Equal(got, []string{"com.x.FooTest.bar"}) {
		t.Fatalf("tests = %v, want com.x.FooTest.bar", out.Rerun.Tests)
	}
	e.removeAndCheck(t)
}

func TestRerunRepeatsWholeCommandWhenNoFailingTestIsFound(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.command(t, "go", `echo "$*" >> "$STATE/args"; if [ ! -f "$STATE/ran" ]; then touch "$STATE/ran"; echo 'something broke'; exit 1; fi; exit 0`)
	out, err := Run(context.Background(), e.request(t, "go test -count=1 ./..."), true, goRerunRule)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Rerun.Passed || len(out.Rerun.Tests) != 0 {
		t.Fatalf("rerun = %+v, want a whole re-run with no tests", out.Rerun)
	}
	want := []string{"test -count=1 ./...", "test -count=1 ./..."}
	if got := readLines(t, filepath.Join(e.state, "args")); !slices.Equal(got, want) {
		t.Fatalf("go runs = %q, want %q", got, want)
	}
	e.removeAndCheck(t)
}
