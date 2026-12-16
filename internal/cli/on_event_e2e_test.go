package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/hooks"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// onEventPlan has two independent tasks: a verifies, b writes the wrong file and blocks.
const onEventPlan = `{
  "goal": "Notify",
  "assumptions": [],
  "tasks": [
    {"id": "a", "title": "A", "kind": "implement", "spec": "write a.txt", "acceptance": ["a.txt exists"],
     "checks": ["test -f a.txt"], "owns": ["a.txt"], "depends_on": [], "size": "S"},
    {"id": "b", "title": "B", "kind": "implement", "spec": "write b.txt", "acceptance": ["b.txt exists"],
     "checks": ["test -f b.txt"], "owns": ["b.txt"], "depends_on": [], "size": "S"}
  ]
}`

const onEventScript = `{"tasks": {
  "g1/a": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "a\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g1/b": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"wrong.txt": "x\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}
}}`

// notifyScript writes the example on_event hook, hooks/examples/notify.sh as embedded by package
// hooks, to a temp dir and returns its path. It needs jq.
func notifyScript(t *testing.T) string {
	t.Helper()
	body, err := hooks.Scripts.ReadFile("examples/notify.sh")
	if err != nil {
		t.Fatalf("the example hook is not embedded: %v", err)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatalf("hooks/examples/notify.sh needs jq, which is not on PATH: install jq to run this test (%v)", err)
	}
	p := filepath.Join(t.TempDir(), "notify.sh")
	if err := os.WriteFile(p, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// onEventRepo makes an initialized repo with a commit on main, the fake script, publish =
// "manual" and the config lines extraCfg (on_event and its environment). It runs `mill init`
// once more after writing the config, so on_event delivery starts before anything is planned.
func onEventRepo(t *testing.T, script, extraCfg string) string {
	t.Helper()
	root := gitRepo(t)
	ctx := context.Background()
	if _, err := gitx.Run(ctx, root, "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	cfg := `check_cmd = "true"
max_attempts = 1
max_parallel = 2
publish = "manual"
worktree_root = "` + t.TempDir() + `"
` + extraCfg + `
[runner]
kind = "fake"
fake_script = "script.json"
[budget.task]
usd = 0.0
`
	if err := os.WriteFile(project.PathsAt(root).Config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init with on_event: %+v", r)
	}
	return root
}

// readLines returns the lines of path, none when it does not exist.
func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	s := strings.TrimRight(string(b), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// countContaining counts the lines that contain every part.
func countContaining(lines []string, parts ...string) int {
	n := 0
	for _, l := range lines {
		ok := true
		for _, p := range parts {
			ok = ok && strings.Contains(l, p)
		}
		if ok {
			n++
		}
	}
	return n
}

// The test sets MILL_NOTIFY_FILE in the process environment (hook_env passes it to the hook),
// so it does not run in parallel.
func TestOnEventNotifyWritesOneLinePerNewItemAndStatusEvent(t *testing.T) {
	notify := notifyScript(t)
	file := filepath.Join(t.TempDir(), "notify.log")
	t.Setenv("MILL_NOTIFY_FILE", file)
	root := onEventRepo(t, onEventScript, fmt.Sprintf("on_event = %q\nhook_env = [\"MILL_NOTIFY_FILE\"]\n", "sh "+notify))
	if lines := readLines(t, file); len(lines) != 0 {
		t.Fatalf("lines before anything happened: %q", lines)
	}

	if r := run(t, root, nil, "plan", "--file", writePlan(t, onEventPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	lines := readLines(t, file)
	if len(lines) != 1 || countContaining(lines, "mill: needs you: ", "approve the plan", "mill plan approve g1") != 1 {
		t.Fatalf("after plan, lines = %q, want one approve-the-plan line", lines)
	}

	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	afterApprove := readLines(t, file)
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitNotVerified {
		t.Fatalf("run: %+v", r)
	}
	lines = readLines(t, file)
	for _, l := range lines {
		if strings.Contains(l, "deliver") {
			t.Errorf("unexpected line %q", l)
		}
	}
	for _, want := range []struct {
		what  string
		parts []string
	}{
		{"approve the plan", []string{"needs you: ", "approve the plan"}},
		{"g1/a verified", []string{"mill: verified g1/a: A (verified"}},
		{"g1/b blocked", []string{"mill: blocked g1/b: B (blocked"}},
		{"review g1/a", []string{"needs you: ", "g1/a", "mill review approve g1/a"}},
		{"blocked g1/b", []string{"needs you: ", "g1/b", "mill run g1 --retry-blocked"}},
	} {
		if n := countContaining(lines, want.parts...); n != 1 {
			t.Errorf("%s: %d lines, want 1:\n%s", want.what, n, strings.Join(lines, "\n"))
		}
	}
	// Each line is a distinct event: no item or status change is reported twice.
	seen := map[string]bool{}
	for _, l := range lines {
		if seen[l] {
			t.Errorf("line %q reported twice:\n%s", l, strings.Join(lines, "\n"))
		}
		seen[l] = true
	}
	if len(lines) <= len(afterApprove) {
		t.Errorf("mill run added no lines: %q", lines)
	}

	// Further passes report nothing new.
	if r := run(t, root, nil, "needs"); r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	if r := groupBRun(t, root, "run", "g1"); r.code == ExitUsage || r.code == ExitError {
		t.Fatalf("second run: %+v", r)
	}
	if again := readLines(t, file); strings.Join(again, "\n") != strings.Join(lines, "\n") {
		t.Errorf("a further needs and run added lines:\nbefore:\n%s\nafter:\n%s", strings.Join(lines, "\n"), strings.Join(again, "\n"))
	}
	s := openTestStore(t, root)
	for id, want := range map[string]string{"g1/a": store.TaskVerified, "g1/b": store.TaskBlocked} {
		if tk, err := s.GetTask(context.Background(), id); err != nil || tk.Status != want {
			t.Errorf("%s = %+v, %v; want %s", id, tk, err, want)
		}
	}
}

// recordingOnEvent is an on_event hook (config lines) that appends one JSON line per run to
// file: the event, task, status and reason of its document.
func recordingOnEvent(t *testing.T, file string) string {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatalf("the recording on_event hook needs jq, which is not on PATH: install jq to run this test (%v)", err)
	}
	return "on_event = '''jq -c '{event, task_id, status, reason}' >> '" + file + "''''\n"
}

// appendBlocked appends a task-status event that blocks id, without delivering it.
func appendBlocked(t *testing.T, root, goal, id, reason string) {
	t.Helper()
	s := openTestStore(t, root)
	if _, err := s.AppendEvent(context.Background(), "task-status", goal, id, store.TaskStatusData{Status: store.TaskBlocked, Reason: reason}); err != nil {
		t.Fatal(err)
	}
}

func TestOnEventReadOnlyCommandsDeliverNothing(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "events.jsonl")
	root := onEventRepo(t, onEventScript, recordingOnEvent(t, file))
	for _, args := range [][]string{{"plan", "--file", writePlan(t, onEventPlan)}, {"plan", "approve", "g1"}} {
		if r := run(t, root, nil, args...); r.code != ExitOK {
			t.Fatalf("%v: %+v", args, r)
		}
	}
	before := readLines(t, file)
	if len(before) == 0 {
		t.Fatal("plan and approve delivered nothing")
	}
	appendBlocked(t, root, "g1", "g1/a", "pending check")
	for _, args := range [][]string{{"needs"}, {"events"}, {"plan", "show", "g1"}, {"task", "list"}, {"task", "show", "g1/a"},
		{"goal", "list"}, {"review"}, {"stats"}, {"version"}, {"doctor"}, {"plan", "approve", "--help"}} {
		run(t, root, nil, args...)
		if lines := readLines(t, file); len(lines) != len(before) {
			t.Fatalf("read-only `mill %s` delivered: %q", strings.Join(args, " "), lines[len(before):])
		}
	}
	// A state-changing command delivers the pending event before it exits.
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	lines := readLines(t, file)
	if len(lines) != len(before)+1 || countContaining(lines, `"event":"blocked"`, `"task_id":"g1/a"`, `"reason":"pending check"`) != 1 {
		t.Fatalf("after init, new lines = %q, want the blocked event delivered once", lines[len(before):])
	}
}

func TestOnEventKeepWatchDeliversEachPass(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "events.jsonl")
	root := onEventRepo(t, onEventScript, recordingOnEvent(t, file))
	for _, args := range [][]string{{"plan", "--file", writePlan(t, onEventPlan)}, {"plan", "approve", "g1"}} {
		if r := run(t, root, nil, args...); r.code != ExitOK {
			t.Fatalf("%v: %+v", args, r)
		}
	}
	waits := 0
	wait := func(ctx context.Context, _ time.Duration) bool {
		waits++
		switch waits {
		case 1:
			appendBlocked(t, root, "g1", "g1/a", "first pass")
			return true
		case 2:
			// The second pass delivered the event appended after the first.
			if n := countContaining(readLines(t, file), `"event":"blocked"`, `"reason":"first pass"`); n != 1 {
				t.Errorf("after the second pass: %d blocked lines, want 1: %q", n, readLines(t, file))
			}
			appendBlocked(t, root, "g1", "g1/b", "second pass")
			return true
		}
		if n := countContaining(readLines(t, file), `"event":"blocked"`, `"reason":"second pass"`); n != 1 {
			t.Errorf("after the third pass: %d blocked lines, want 1: %q", n, readLines(t, file))
		}
		return false
	}
	var out, errb bytes.Buffer
	env := Env{Stdout: &out, Stderr: &errb, Dir: root, KeepWait: wait}
	if code := Run(context.Background(), env, []string{"keep", "--watch"}); code != ExitOK {
		t.Fatalf("keep --watch = %d\nstdout:\n%s\nstderr:\n%s", code, out.String(), errb.String())
	}
	if waits != 3 {
		t.Errorf("waits = %d, want 3", waits)
	}
	if strings.Contains(errb.String(), "deliver on_event") {
		t.Errorf("stderr reports a delivery failure:\n%s", errb.String())
	}
}

func TestOnEventRunWatchDeliversEachPass(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "events.jsonl")
	root, _ := rwRepo(t, recordingOnEvent(t, file))
	waits := 0
	wait := func(ctx context.Context, _ time.Duration) bool {
		waits++
		if waits == 1 {
			appendBlocked(t, root, "g2", "g2/a", "watch pass")
			return rwSleep(ctx)
		}
		// The pass after the first wait delivered the event appended in it.
		if n := countContaining(readLines(t, file), `"event":"blocked"`, `"task_id":"g2/a"`, `"reason":"watch pass"`); n != 1 {
			t.Errorf("after the second watch pass: %d blocked lines, want 1: %q", n, readLines(t, file))
		}
		return false
	}
	r := rwRun(t, context.Background(), root, wait, "run", "g2")
	if waits != 2 {
		t.Fatalf("waits = %d, want 2; run: %+v", waits, r)
	}
	if strings.Contains(r.stderr, "deliver on_event") {
		t.Errorf("stderr reports a delivery failure:\n%s", r.stderr)
	}
	// The published task's verified event was delivered too, once.
	if n := countContaining(readLines(t, file), `"event":"verified"`, `"task_id":"g2/a"`); n != 1 {
		t.Errorf("verified lines of g2/a = %d, want 1: %q", n, readLines(t, file))
	}
}
