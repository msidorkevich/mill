package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// countRuns is shell that records one more run of a gate command in counter and sets n to
// the number of runs so far, using only shell builtins: it appends a line (one O_APPEND write)
// and counts the lines with read. A run cut short records itself or not at all, and no forked
// helper (cat, a $(...) subshell) can fail under load and silently reset the count. When the
// counter cannot be read, n stays 0 and the script fails with exit 2 instead of guessing.
func countRuns(counter string) string {
	return "echo run >> '" + counter + "' || exit 2\n" +
		"n=0; while read -r _; do n=$((n+1)); done < '" + counter + "'\n" +
		"[ \"$n\" -ge 1 ] || { echo 'could not count the runs in " + counter + "'; exit 2; }\n"
}

// runScript writes a gate script whose output depends on how often it has run: run k runs
// runs[k-1], and runs past the end exit 0. It returns the gate command and the counter file.
func runScript(t *testing.T, runs ...string) (cmd, counter string) {
	t.Helper()
	dir := t.TempDir()
	counter = filepath.Join(dir, "count")
	body := countRuns(counter) + "case $n in\n"
	for k, r := range runs {
		body += strconv.Itoa(k+1) + ")\n" + r + "\n;;\n"
	}
	body += "esac\nexit 0\n"
	path := filepath.Join(dir, "gate.sh")
	testenv.WriteExecutable(t, path, []byte(body))
	return "sh '" + path + "'", counter
}

func goFails(tests ...string) string {
	s := ""
	for _, x := range tests {
		s += fail(x)
	}
	return s + goFailFooter
}

// assertRuns checks that the gate command ran want times: one counter line per run.
func assertRuns(t *testing.T, e *env, id, counter string, want int) {
	t.Helper()
	b, err := os.ReadFile(counter)
	if err != nil {
		t.Fatalf("read the run counter: %v\n%s", err, gateLogs(t, e, id))
	}
	if got := strings.Count(string(b), "\n"); got != want {
		t.Fatalf("gate command ran %d time(s), want %d\n%s", got, want, gateLogs(t, e, id))
	}
}

// gateLogs returns every gate log of task id with its contents, and the first gate's result
// per command, so a failed assertion shows how each run ended (e.g. timed out, killed).
func gateLogs(t *testing.T, e *env, id string) string {
	t.Helper()
	var sb strings.Builder
	for _, ev := range e.events(t, id, "task-gate") {
		fmt.Fprintf(&sb, "task-gate attempt %v: %v\n", ev["attempt"], jsonString(t, ev["result"]))
	}
	root := filepath.Join(e.p.Paths.Runs, id)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasPrefix(d.Name(), "gate-") {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		fmt.Fprintf(&sb, "%s:\n%s\n", rel, b)
		return nil
	})
	if err != nil {
		fmt.Fprintf(&sb, "listing the gate logs under %s failed: %v\n", root, err)
	}
	return sb.String()
}

// unniced runs the test's gate commands without gate_nice. Under a check that mill already
// runs niced, nicing them again puts these tiny scripts at the lowest priority on the
// machine, where CPU-bound neighbours can starve them into the wall-clock gate timeout.
func unniced(c *config.Config) { c.GateNice = 0 }

func flakyTestsOf(t *testing.T, ev map[string]any, cmd string) []string {
	t.Helper()
	all, _ := ev["tests"].(map[string]any)
	list, ok := all[cmd].([]any)
	if !ok {
		t.Fatalf("no flaky tests for %q in event %v", cmd, ev)
	}
	var out []string
	for _, v := range list {
		out = append(out, v.(string))
	}
	return out
}

func oneAttempt(c *config.Config) { c.MaxAttempts = 1 }

func TestDisjointGoTestFailuresThenPassAreFlaky(t *testing.T) {
	t.Parallel()
	cmd, counter := runScript(t, goFails("TestA"), goFails("TestB"))
	e := setup(t, cmd, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, oneAttempt)
	e.task(t, "disjoint")
	out := e.run(t, "disjoint")
	if out.Status != store.TaskVerified || out.Attempts != 1 {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	assertRuns(t, e, "disjoint", counter, 3)
	evs := e.events(t, "disjoint", "gate-flaky")
	if len(evs) != 1 {
		t.Fatalf("gate-flaky events = %v", evs)
	}
	if cmds, _ := evs[0]["commands"].([]any); len(cmds) != 1 || cmds[0] != cmd {
		t.Fatalf("gate-flaky commands = %v", evs[0]["commands"])
	}
	if got := flakyTestsOf(t, evs[0], cmd); !slices.Equal(got, []string{"TestA", "TestB"}) {
		t.Fatalf("flaky tests = %v", got)
	}
	if _, err := os.Stat(filepath.Join(e.p.Paths.Runs, "disjoint", "a1", "rerun2", "gate-1.log")); err != nil {
		t.Fatalf("third run log: %v", err)
	}
}

func TestDisjointGoTestFailuresThenOnlyNewFailuresAreFlaky(t *testing.T) {
	t.Parallel()
	cmd, counter := runScript(t, goFails("TestA"), goFails("TestB"), goFails("TestC"))
	e := setup(t, cmd, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, oneAttempt)
	e.task(t, "newfail")
	out := e.run(t, "newfail")
	if out.Status != store.TaskVerified || out.Attempts != 1 {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	assertRuns(t, e, "newfail", counter, 3)
	evs := e.events(t, "newfail", "gate-flaky")
	if len(evs) != 1 {
		t.Fatalf("gate-flaky events = %v", evs)
	}
	if got := flakyTestsOf(t, evs[0], cmd); !slices.Equal(got, []string{"TestA", "TestB", "TestC"}) {
		t.Fatalf("flaky tests = %v", got)
	}
}

func TestGoTestFailingInTwoOfThreeRunsIsTheOnlyFinding(t *testing.T) {
	t.Parallel()
	cmd, counter := runScript(t, goFails("TestA"), goFails("TestB"), goFails("TestA", "TestC"))
	e := setup(t, cmd, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
	}, func(c *config.Config) { oneAttempt(c); unniced(c) })
	e.task(t, "twice")
	out := e.run(t, "twice")
	if out.Status != store.TaskBlocked || !strings.Contains(out.Reason, "not verified after 1 attempt(s)") {
		t.Fatalf("outcome = %+v\n%s%s", out, e.out, gateLogs(t, e, "twice"))
	}
	assertRuns(t, e, "twice", counter, 3)
	if evs := e.events(t, "twice", "gate-flaky"); len(evs) != 0 {
		t.Fatalf("gate-flaky recorded for a real failure: %v", evs)
	}
	f, _ := LastFindings(context.Background(), e.p.Store, "twice")
	if len(f) != 1 || !strings.Contains(f[0].Issue, "failing in two of three runs: TestA.") ||
		!strings.Contains(f[0].Issue, "TestA broke") ||
		strings.Contains(f[0].Issue, "TestB") || strings.Contains(f[0].Issue, "TestC") {
		t.Fatalf("findings = %+v", f)
	}
}

func TestOverlappingGoTestFailuresAreARealFailureWithoutThirdRun(t *testing.T) {
	t.Parallel()
	cmd, counter := runScript(t, goFails("TestA"), goFails("TestA", "TestB"))
	e := setup(t, cmd, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
	}, func(c *config.Config) { oneAttempt(c); unniced(c) })
	e.task(t, "overlap")
	out := e.run(t, "overlap")
	if out.Status != store.TaskBlocked || !strings.Contains(out.Reason, "not verified after 1 attempt(s)") {
		t.Fatalf("outcome = %+v\n%s%s", out, e.out, gateLogs(t, e, "overlap"))
	}
	assertRuns(t, e, "overlap", counter, 2)
	if evs := e.events(t, "overlap", "gate-flaky"); len(evs) != 0 {
		t.Fatalf("gate-flaky recorded for a real failure: %v", evs)
	}
	f, _ := LastFindings(context.Background(), e.p.Store, "overlap")
	if len(f) != 1 || !strings.Contains(f[0].Issue, "`"+cmd+"` failed (exit 1)") {
		t.Fatalf("findings = %+v", f)
	}
}

func TestNonGoCommandFailingTwiceIsARealFailure(t *testing.T) {
	t.Parallel()
	cmd, counter := runScript(t, "echo 'FAIL src/a.test.js'; exit 1", "echo 'FAIL src/b.test.js'; exit 1")
	e := setup(t, cmd, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
	}, oneAttempt)
	e.task(t, "nongo2")
	out := e.run(t, "nongo2")
	if out.Status != store.TaskBlocked || !strings.Contains(out.Reason, "not verified after 1 attempt(s)") {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	assertRuns(t, e, "nongo2", counter, 2)
	if evs := e.events(t, "nongo2", "gate-flaky"); len(evs) != 0 {
		t.Fatalf("gate-flaky recorded for a real failure: %v", evs)
	}
	f, _ := LastFindings(context.Background(), e.p.Store, "nongo2")
	if len(f) != 1 || !strings.Contains(f[0].Issue, "`"+cmd+"` failed (exit 1)") {
		t.Fatalf("findings = %+v", f)
	}
}

func TestUnparseableThirdRunIsARealFailure(t *testing.T) {
	t.Parallel()
	cmd, counter := runScript(t, goFails("TestA"), goFails("TestB"), "echo 'segfault'; exit 1")
	e := setup(t, cmd, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
	}, oneAttempt)
	e.task(t, "undecided")
	out := e.run(t, "undecided")
	if out.Status != store.TaskBlocked || !strings.Contains(out.Reason, "not verified after 1 attempt(s)") {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	assertRuns(t, e, "undecided", counter, 3)
	if evs := e.events(t, "undecided", "gate-flaky"); len(evs) != 0 {
		t.Fatalf("gate-flaky recorded although the check could not decide: %v", evs)
	}
	f, _ := LastFindings(context.Background(), e.p.Store, "undecided")
	if len(f) != 1 || !strings.Contains(f[0].Issue, "`"+cmd+"` failed (exit 1)") || !strings.Contains(f[0].Issue, "TestA") {
		t.Fatalf("findings = %+v", f)
	}
}

// TestLoadSensitiveGateScriptsNeedNoForkedCommands runs the gate scripts of the triage, resume
// and start-failure tests with only sh on PATH. Under heavy load a fork or exec can be refused;
// a script that forks cat, grep or touch then miscounts its runs or fails the wrong run, and
// the test that uses it fails although the pipeline is right. Builtin-only scripts cannot.
func TestLoadSensitiveGateScriptsNeedNoForkedCommands(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	if err := os.Symlink("/bin/sh", filepath.Join(bin, "sh")); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	hello := func(s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(work, "hello.txt"), []byte(s+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// run runs cmd as the gate does and returns its exit code and output.
	run := func(cmd string) (int, string) {
		t.Helper()
		c := exec.Command("/bin/sh", "-c", "exec 2>&1\n"+cmd)
		c.Dir, c.Env = work, []string{"PATH=" + bin}
		b, err := c.Output()
		var ee *exec.ExitError
		if err != nil && !errors.As(err, &ee) {
			t.Fatalf("run %q: %v", cmd, err)
		}
		return c.ProcessState.ExitCode(), string(b)
	}
	expect := func(name, cmd string, wantExit int, wantOut ...string) {
		t.Helper()
		code, out := run(cmd)
		if code != wantExit {
			t.Fatalf("%s: exit %d, want %d; output:\n%s", name, code, wantExit, out)
		}
		for _, w := range wantOut {
			if !strings.Contains(out, w) {
				t.Fatalf("%s: output lacks %q:\n%s", name, w, out)
			}
		}
	}

	cmd, counter := runScript(t, goFails("TestA"), goFails("TestB"))
	expect("runScript run 1", cmd, 1, "--- FAIL: TestA")
	expect("runScript run 2", cmd, 1, "--- FAIL: TestB")
	expect("runScript run 3", cmd, 0)
	if b, err := os.ReadFile(counter); err != nil || strings.Count(string(b), "\n") != 3 {
		t.Fatalf("run counter = %q (%v), want 3 runs", b, err)
	}

	flaky := failsFirstRun(filepath.Join(t.TempDir(), "count"))
	expect("failsFirstRun run 1", flaky, 1)
	expect("failsFirstRun run 2", flaky, 0)
	expect("failsFirstRun run 3", flaky, 0)

	hello("hello")
	marker := helloFailsFirstRun(filepath.Join(t.TempDir(), "flaky"))
	expect("helloFailsFirstRun run 1", marker, 1)
	expect("helloFailsFirstRun run 2", marker, 0)

	gate := goGateScript(t, badFailsTwoTests)
	hello("bad")
	expect("badFailsTwoTests on bad", gate, 1, "--- FAIL: TestA", "--- FAIL: TestFlakyB")
	hello("fixed")
	expect("badFailsTwoTests on fixed", gate, 0)
}
