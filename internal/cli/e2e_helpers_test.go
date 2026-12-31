package cli

// Helpers the end-to-end tests (the *_e2e_test.go files, built only with -tags e2e) share
// with the untagged tests. This file has no build tag so both builds compile them.

import (
	"context"
	_ "embed"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

const (
	ciE2ETask = "g1/a"
	ciE2EURL  = "https://example.test/pr/1"
	// ciE2EInterval is status_interval: long enough that it never elapses during the test, so
	// only a new head or a non-final state makes a query due.
	ciE2EInterval = time.Hour
)

// ciE2ESetup publishes g1/a to a bare remote with the fake runner, configures the scripted
// status hook with ci_fix, and leaves the fake script set up for one fixing run of g1/a.
func ciE2ESetup(t *testing.T) (root, bare string, h *ciPollHook) {
	t.Helper()
	root, bare = publishedGoal(t)
	if r := run(t, root, nil, "review", "approve", ciE2ETask); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	h = ciPollConfigure(t, root, ciE2EInterval.String())
	cfgPath := project.PathsAt(root).Config
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, append([]byte("ci_fix = true\n"), raw...), 0o644); err != nil {
		t.Fatal(err)
	}
	tuiManualPublish(t, root)
	// Every mill process loads the script afresh, so these are the first steps of the next run.
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(fanInScript(`{"a.txt": "fixed\n"}`)), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, bare, h
}

// ciE2EStatus makes the status hook report state with checks for g1/a.
func ciE2EStatus(t *testing.T, h *ciPollHook, state string, checks ...hook.StatusCheck) {
	t.Helper()
	if checks == nil {
		checks = []hook.StatusCheck{}
	}
	b, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: state, URL: ciE2EURL, Checks: checks})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir, strings.ReplaceAll(ciE2ETask, "/", "_")+".json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// rsbWantSentBack fails unless task id is pending and marked sent back for the failure of check
// at the commit sha, with one ci-fix-started event.
func rsbWantSentBack(t *testing.T, s *store.Store, id, sha, check string) {
	t.Helper()
	ctx := context.Background()
	tk, err := s.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if want := "CI failed at " + sha[:8] + ": " + check; tk.Status != store.TaskPending || !tk.SentBack || tk.Reason != want {
		t.Errorf("%s = %s %q, sent back %v; want pending, sent back with %q", id, tk.Status, tk.Reason, tk.SentBack, want)
	}
	if n := rsbStarted(t, s, id); n != 1 {
		t.Errorf("%s has %d %s events, want 1", id, n, keeper.CIFixStartedEvent)
	}
}

// ciE2EColumn is the CI column of g1/a in `mill review`.
func ciE2EColumn(t *testing.T, root string) string {
	t.Helper()
	r := run(t, root, nil, "review")
	if r.code != ExitOK {
		t.Fatalf("review: %+v", r)
	}
	return ciDisplayColumn(t, r.stdout, ciE2ETask)
}

func modelsE2EShowTask(t *testing.T, root, id string) modelsE2ETaskShow {
	t.Helper()
	r := run(t, root, nil, "task", "show", id, "--json")
	if r.code != ExitOK {
		t.Fatalf("task show %s --json: %+v", id, r)
	}
	var v modelsE2ETaskShow
	if err := json.Unmarshal([]byte(r.stdout), &v); err != nil {
		t.Fatalf("task show %s --json: %v\n%s", id, err, r.stdout)
	}
	return v
}

// modelsE2EAttempt returns the attempt of role and number n, failing the test when absent.
func modelsE2EAttempt(t *testing.T, v modelsE2ETaskShow, id, role string, n int) store.Attempt {
	t.Helper()
	for _, a := range v.Attempts {
		if a.Role == role && a.N == n {
			return a
		}
	}
	t.Fatalf("%s: no %s attempt %d in %+v", id, role, n, v.Attempts)
	return store.Attempt{}
}

// modelsE2EWantModel checks the model and reason recorded for one attempt.
func modelsE2EWantModel(t *testing.T, v modelsE2ETaskShow, id, role string, n int, model, reason string) {
	t.Helper()
	a := modelsE2EAttempt(t, v, id, role, n)
	if a.Model != model || a.ModelReason != reason {
		t.Errorf("%s %s attempt %d ran on %q (%q), want %q (%q)", id, role, n, a.Model, a.ModelReason, model, reason)
	}
}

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

// recordingOnEvent is an on_event hook (config lines) that appends one JSON line per run to
// file: the event, task, status and reason of its document.
func recordingOnEvent(t *testing.T, file string) string {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatalf("the recording on_event hook needs jq, which is not on PATH: install jq to run this test (%v)", err)
	}
	return "on_event = '''jq -c '{event, task_id, status, reason}' >> '" + file + "''''\n"
}

const loopE2EParallel = "max_parallel = 2\nmax_parallel_gates = 2\nmax_in_flight = 2\n"

// loopE2EWaits counts the waits of the run's merge timer.
type loopE2EWaits struct{ merge atomic.Int32 }

// loopE2EStart starts `mill <args>` with watching enabled, an injected clock and millisecond
// merge and keep waits. At cleanup every barrier is released, the run is cancelled and waited for.
func loopE2EStart(t *testing.T, root string, g *gates, w *loopE2EWaits, args ...string) *asyncRun {
	t.Helper()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithCancel(context.Background())
	r := startAsyncRun(func(stdout, stderr io.Writer) int {
		return Run(ctx, Env{Stdout: stdout, Stderr: stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, EventsPoll: groupBPoll,
			Now:       func() time.Time { return now },
			KeepWait:  func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) },
			MergeWait: func(ctx context.Context, _ time.Duration) bool { w.merge.Add(1); return rwSleep(ctx) },
			RunWatch:  true}, args)
	})
	t.Cleanup(func() {
		g.release(t, "all")
		cancel()
		r.finish(t)
	})
	return r
}

// gates hands out barrier checks and releases them. Each check waits in its own process
// group, killed when the test ends, and gives up on its own once dir is gone. It has no time
// limit: a task can be held across other tasks' whole runs, which under -race on a loaded
// machine take minutes, and a barrier that gave up on its own would fail its gate.
type gates struct {
	dir    string
	groups *testenv.Groups
}

func newGates(t *testing.T) *gates {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &gates{dir: dir, groups: testenv.NewGroups(t)}
}

// hold is a task check that waits until name (or every barrier) is released. When the wait
// gives up (once dir is gone) or is killed, the check exits 1 at once, so whatever the check
// runs after it (joined with "; ") never passes a gate the test did not release.
func (g *gates) hold(name string) string {
	return "{ " + g.groups.Script(testenv.WaitForFileUntilGoneScript(g.dir, name, "all")) + "; } || exit 1"
}

func (g *gates) release(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(g.dir, n), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// schedTask is one plan task: it writes file and its check waits on barrier (none when "").
type schedTask struct {
	id, file, barrier string
	owns              []string
	deps              []string
}

// schedPlan renders a plan whose tasks write their file and check it, after their barrier.
func schedPlan(t *testing.T, g *gates, goal string, tasks ...schedTask) string {
	t.Helper()
	pl := plan.Plan{Goal: goal, Assumptions: []string{}}
	for _, x := range tasks {
		check := "test -f " + x.file
		if x.barrier != "" {
			check = g.hold(x.barrier) + "; " + check
		}
		owns := x.owns
		if owns == nil {
			owns = []string{x.file}
		}
		deps := x.deps
		if deps == nil {
			deps = []string{}
		}
		pl.Tasks = append(pl.Tasks, taskspec.Spec{ID: x.id, Title: x.id, Kind: "implement", Spec: "write " + x.file,
			Acceptance: []string{x.file + " exists"}, Checks: []string{check}, Owns: owns, DependsOn: deps, Size: "S"})
	}
	b, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// schedScript is a per-task fake script: each task writes files[id] (a file name) once.
func schedScript(files map[string]string) string {
	var parts []string
	for id, f := range files {
		parts = append(parts, `"`+id+`": `+taskSteps(`{"`+f+`": "x\n"}`))
	}
	return `{"tasks": {` + strings.Join(parts, ",\n") + `}}`
}

// schedRepo makes an initialized repo with a commit on main, the fake script and the given
// max_parallel (also as max_parallel_gates, so tasks can be held in their gates together, and
// as max_in_flight, so tasks held in gates still bound the tasks started), without goals.
func schedRepo(t *testing.T, script string, maxParallel int) string {
	t.Helper()
	return schedRepoCfg(t, script, "max_parallel = "+itoa(maxParallel)+"\nmax_parallel_gates = "+itoa(maxParallel)+"\nmax_in_flight = "+itoa(maxParallel)+"\n")
}

// schedRepoCfg is schedRepo with the parallelism settings given as config lines.
func schedRepoCfg(t *testing.T, script, parallel string) string {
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
publish = "manual"
` + parallel + `worktree_root = "` + t.TempDir() + `"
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
	return root
}

// approvePlan plans and approves body as the goal id the repository gives it next.
func approvePlan(t *testing.T, root, id, body string) {
	t.Helper()
	if r := run(t, root, nil, "plan", "--file", writePlan(t, body)); r.code != ExitOK || !strings.Contains(r.stdout, id) {
		t.Fatalf("plan %s: %+v", id, r)
	}
	if r := run(t, root, nil, "plan", "approve", id); r.code != ExitOK {
		t.Fatalf("plan approve %s: %+v", id, r)
	}
}

// startRun starts `mill run` in a goroutine. At cleanup every barrier is released and the
// run is waited for, so no run outlives its test.
func startRun(t *testing.T, root string, g *gates) *asyncRun {
	t.Helper()
	r := startAsyncRun(func(stdout, stderr io.Writer) int {
		return Run(context.Background(), Env{Stdout: stdout, Stderr: stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll}, []string{"run"})
	})
	t.Cleanup(func() {
		if err := os.WriteFile(filepath.Join(g.dir, "all"), nil, 0o644); err != nil {
			t.Error(err)
		}
		runwCleanupReceive(t, "mill run to end", runwOutput(r.stdout, r.stderr), r.done)
	})
	return r
}

// statusOf reads a task's status and phase.
func statusOf(t *testing.T, s *store.Store, id string) (status, phase string) {
	t.Helper()
	tk, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk.Status, tk.Phase
}

// waitSched waits until cond holds, failing with the run's output at once when the run
// returns first, or when the test binary is about to reach its deadline.
func waitSched(t *testing.T, r *asyncRun, what string, cond func() bool) {
	t.Helper()
	runwEventuallyUntil(t, what, runwOutput(r.stdout, r.stderr), r.ended(), cond)
}

// waitHeld waits until every task in ids is running its gate (held at its barrier).
func waitHeld(t *testing.T, s *store.Store, r *asyncRun, ids ...string) {
	t.Helper()
	waitSched(t, r, strings.Join(ids, ", ")+" to be held in the gate", func() bool {
		for _, id := range ids {
			if st, ph := statusOf(t, s, id); !inGate(t, s, id, st, ph) {
				return false
			}
		}
		return true
	})
	if strings.Contains(r.stdout.String(), "mill error") {
		t.Fatalf("run reported a mill error:\n%s", r.stdout)
	}
}

// inGate reports whether task id, read as status st in phase ph, is running its gate: in
// phase gate (a gate it runs itself, say on a move), or in phase gate-wait while its queued
// gate command runs.
func inGate(t *testing.T, s *store.Store, id, st, ph string) bool {
	t.Helper()
	if st != store.TaskRunning {
		return false
	}
	if ph == store.PhaseGate {
		return true
	}
	if ph != store.PhaseGateWait {
		return false
	}
	cs, err := s.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		if c.TaskID == id && c.Kind == store.CommandGate && c.State == store.CommandRunning {
			return true
		}
	}
	return false
}

// waitStatus waits until task id has status want.
func waitStatus(t *testing.T, s *store.Store, r *asyncRun, id, want string) {
	t.Helper()
	waitSched(t, r, id+" to be "+want, func() bool {
		st, _ := statusOf(t, s, id)
		return st == want
	})
}

// smeRun runs mill with millisecond poll intervals and fails the test unless it exits 0.
func smeRun(t *testing.T, root string, args ...string) result {
	t.Helper()
	r := runEnv(t, root, Env{SchedulerPoll: time.Millisecond, TaskRunPoll: time.Millisecond}, args...)
	if r.code != ExitOK {
		t.Fatalf("mill %s: %+v", strings.Join(args, " "), r)
	}
	return r
}

// smeMerge merges the remote branch src into the remote branch dst with a merge commit in the
// forge clone dir, as the review host does when a review is merged.
func smeMerge(t *testing.T, dir, src, dst string) {
	t.Helper()
	gitC(t, dir, "fetch", "-q", "--prune", "origin")
	gitC(t, dir, "checkout", "-q", "-B", dst, "origin/"+dst)
	gitC(t, dir, "merge", "-q", "--no-ff", "-m", "Merge "+src, "origin/"+src)
	gitC(t, dir, "push", "-q", "origin", dst)
}

// tuiManualPublish sets publish = "manual" in the repo's config unless the config already
// sets publish, so `mill run` leaves verified tasks unapproved.
func tuiManualPublish(t *testing.T, root string) {
	t.Helper()
	path := project.PathsAt(root).Config
	cfg, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(cfg), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "publish") {
			return
		}
	}
	if err := os.WriteFile(path, append([]byte("publish = \"manual\"\n"), cfg...), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeHerdr writes the embedded fake herdr to a temp dir and returns an Env.LookPath that finds it
// as herdr (other programs come from PATH) and its log file. It is the only fake herdr of
// package cli; callers inject HERDR_ENV (and HERDR_WORKSPACE_ID) through Env.Getenv.
func fakeHerdr(t *testing.T) (lookPath func(string) (string, error), log string) {
	t.Helper()
	dir := t.TempDir()
	testenv.WriteExecutable(t, filepath.Join(dir, "herdr"), tuiHerdr)
	lookPath = func(file string) (string, error) {
		if file == "herdr" {
			return filepath.Join(dir, "herdr"), nil
		}
		return exec.LookPath(file)
	}
	return lookPath, filepath.Join(dir, "herdr.log")
}

// rsbStarted is the number of ci-fix-started events of task id.
func rsbStarted(t *testing.T, s *store.Store, id string) (n int) {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Kind == keeper.CIFixStartedEvent {
			n++
		}
	}
	return n
}

// modelsE2ETaskShow is the part of `task show --json` these tests read.
type modelsE2ETaskShow struct {
	Task struct {
		Status     string `json:"status"`
		Complexity string `json:"complexity"`
	} `json:"task"`
	Attempts []store.Attempt `json:"attempts"`
}

// tuiHerdr is testdata/tui/herdr, the fake herdr program, embedded at build time.
//
//go:embed testdata/tui/herdr
var tuiHerdr []byte

// finish waits for the run to end and returns its exit code.
func (r *asyncRun) finish(t *testing.T) int {
	t.Helper()
	code := runwReceive(t, "mill run to end", runwOutput(r.stdout, r.stderr), r.done)
	r.done <- code
	return code
}
