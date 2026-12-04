package keeper

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/testenv"
)

// flakyGo puts a scripted `go` first on PATH for the gate. Each run appends its arguments as
// one line to the returned args file, then runs body (/bin/sh) in the probe worktree; $STATE is
// a directory the script may keep markers in. The tests that use it change PATH, so they do
// not run in parallel.
func flakyGo(t *testing.T, body string) (argsFile string) {
	t.Helper()
	bin := t.TempDir()
	state := t.TempDir()
	argsFile = filepath.Join(state, "args")
	script := "#!/bin/sh\nSTATE=" + state + "\necho \"$*\" >> \"$STATE/args\"\n" + body + "\n"
	testenv.WriteExecutable(t, filepath.Join(bin, "go"), []byte(script))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return argsFile
}

// flakyArgs returns the recorded arguments of each scripted `go` run.
func flakyArgs(t *testing.T, argsFile string) []string {
	t.Helper()
	b, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

// goRerun sets a rerun rule narrowing a plain go test command to its failing tests.
func goRerun(e *combinedEnv) {
	e.o.Cfg.Rerun = &config.RerunRule{
		Match:  `^go test (?P<args>.*)$`,
		Except: `(^|\s)--?(run|args)(=|\s|$)|[;&|<>` + "`" + `$()'"\\]`,
		Cmd:    "go test -run {tests} {args}",
	}
}

// flakyFail prints a go test failure of test and exits 1.
func flakyFail(test string) string {
	return "echo '--- FAIL: " + test + " (0.00s)'; echo FAIL; printf 'FAIL\\texample.com/p\\t0.01s\\n'; exit 1"
}

// flakyEvents returns the data of every combined-flaky event.
func flakyEvents(t *testing.T, e *combinedEnv) []map[string]any {
	t.Helper()
	evs, err := e.o.Store.Events(context.Background(), 0, 10000)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, ev := range evs {
		if ev.Kind != "combined-flaky" {
			continue
		}
		var d map[string]any
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

// flakyAssertNoneHeldBack checks every task is still verified without a combined-check reason.
func flakyAssertNoneHeldBack(t *testing.T, e *combinedEnv) {
	t.Helper()
	for _, id := range e.ids {
		task, err := e.o.Store.GetTask(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if task.Status != "verified" || strings.Contains(task.Reason, "combined check") {
			t.Fatalf("%s status = %s reason = %q, want verified and not held back", id, task.Status, task.Reason)
		}
	}
}

func TestCombinedFailureThatPassesOnRerunIsFlakyNotBisected(t *testing.T) {
	// The Go tests fail on their first run only.
	argsFile := flakyGo(t, `if [ ! -f "$STATE/ran" ]; then touch "$STATE/ran"; `+flakyFail("TestFlaky/sub")+`; fi; exit 0`)
	e := combinedSetup(t, "go test -count=1 ./...", []string{"a", "b", "c"}, nil)
	goRerun(e)
	res, err := Combined(context.Background(), e.o)
	if err != nil {
		t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
	}
	if !res.Ran || !res.Passed || res.Culprit != "" || res.Partner != "" || len(res.Probes) != 1 {
		t.Fatalf("result = %+v, want green after one probe\nlog:\n%s", res, e.out)
	}
	args := flakyArgs(t, argsFile)
	want := []string{"test -count=1 ./...", "test -run ^(TestFlaky)$ -count=1 ./..."}
	if strings.Join(args, "\n") != strings.Join(want, "\n") {
		t.Fatalf("go runs = %q, want %q (only the failing test re-run)", args, want)
	}
	evs := flakyEvents(t, e)
	if len(evs) != 1 {
		t.Fatalf("combined-flaky events = %v, want 1", evs)
	}
	raw, _ := json.Marshal(evs[0])
	if !strings.Contains(string(raw), "TestFlaky/sub") || !strings.Contains(string(raw), "go test -count=1 ./...") {
		t.Fatalf("combined-flaky event = %s, want the command and the test named", raw)
	}
	if !strings.Contains(e.out.String(), "1 test(s) failed once and passed on re-run: TestFlaky/sub") {
		t.Fatalf("log:\n%s", e.out)
	}
	if n := len(e.events(t, "combined-conflict")); n != 0 {
		t.Fatalf("combined-conflict events = %d, want none", n)
	}
	flakyAssertNoneHeldBack(t, e)
	e.assertNoThrowaway(t)
}

func TestCombinedRepeatingFailureIsBisectedToThePair(t *testing.T) {
	// a and b together fail every time.
	argsFile := flakyGo(t, `if [ -f a.txt ] && [ -f b.txt ]; then `+flakyFail("TestClash")+`; fi; exit 0`)
	e := combinedSetup(t, "go test ./...", []string{"a", "b"}, nil)
	goRerun(e)
	res, err := Combined(context.Background(), e.o)
	if err != nil {
		t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
	}
	a, b := e.ids[0], e.ids[1]
	if !res.Ran || res.Passed || res.Culprit != b || res.Partner != a || !strings.Contains(res.Failed, "go test ./...") {
		t.Fatalf("result = %+v, want culprit %s partner %s\nlog:\n%s", res, b, a, e.out)
	}
	if n := len(e.events(t, "combined-conflict")); n != 1 {
		t.Fatalf("combined-conflict events = %d, want 1", n)
	}
	if evs := flakyEvents(t, e); len(evs) != 0 {
		t.Fatalf("combined-flaky events = %v, want none", evs)
	}
	// Probes: [a b] red, the base green, [a] green, [b] green, [a b] red; each red probe re-ran
	// its test once.
	var reruns int
	for _, a := range flakyArgs(t, argsFile) {
		if a == "test -run ^(TestClash)$ ./..." {
			reruns++
		}
	}
	if len(res.Probes) != 5 || reruns != 2 {
		t.Fatalf("probes = %d, re-runs = %d, want 5 and 2\nlog:\n%s", len(res.Probes), reruns, e.out)
	}
}

func TestCombinedBisectProbeThatPassesOnRerunDoesNotCount(t *testing.T) {
	// b and c clash every time; a and b without c fail once only. Counted, the [a b] probe
	// would make b the culprit; re-run, it is green and c is the culprit with partner b.
	flakyGo(t, `if [ -f b.txt ] && [ -f c.txt ]; then `+flakyFail("TestClash")+`; fi
if [ -f a.txt ] && [ -f b.txt ] && [ ! -f "$STATE/ab" ]; then touch "$STATE/ab"; `+flakyFail("TestOnce")+`; fi
exit 0`)
	e := combinedSetup(t, "go test ./...", []string{"a", "b", "c"}, nil)
	res, err := Combined(context.Background(), e.o)
	if err != nil {
		t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
	}
	b, c := e.ids[1], e.ids[2]
	if res.Passed || res.Culprit != c || res.Partner != b {
		t.Fatalf("result = %+v, want culprit %s partner %s\nlog:\n%s", res, c, b, e.out)
	}
	evs := flakyEvents(t, e)
	if len(evs) != 1 {
		t.Fatalf("combined-flaky events = %v, want 1", evs)
	}
	if raw, _ := json.Marshal(evs[0]); !strings.Contains(string(raw), "TestOnce") {
		t.Fatalf("combined-flaky event = %s, want TestOnce", raw)
	}
}
