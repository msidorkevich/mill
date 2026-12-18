package cli

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/sysload"
	"github.com/msidorkevich/mill/internal/testenv"
)

// liveConfigPlan is goal g1: s (size S) first, then x (size M) and y (size S), both
// depending on s only.
const liveConfigPlan = `{
  "goal": "Live",
  "assumptions": [],
  "tasks": [
    {"id": "s", "title": "S", "kind": "implement", "spec": "write s.txt", "acceptance": ["s.txt exists"],
     "checks": ["test -f s.txt"], "owns": ["s.txt"], "depends_on": [], "size": "S"},
    {"id": "x", "title": "X", "kind": "implement", "spec": "write x.txt", "acceptance": ["x.txt exists"],
     "checks": ["test -f x.txt"], "owns": ["x.txt"], "depends_on": ["s"], "size": "%XSIZE%"},
    {"id": "y", "title": "Y", "kind": "implement", "spec": "write y.txt", "acceptance": ["y.txt exists"],
     "checks": ["test -f y.txt"], "owns": ["y.txt"], "depends_on": ["s"], "size": "S"}
  ]
}`

// liveConfigScript passes each task at its first attempt; every agent reports usage.
const liveConfigScript = `{"tasks": {
  "g1/s": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"s.txt": "s\n"}, "usage": [{"cost_usd": 0.1}]}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}, "usage": [{"cost_usd": 0.01}]}]},
  "g1/x": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"x.txt": "x\n"}, "usage": [{"cost_usd": 0.1}]}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}, "usage": [{"cost_usd": 0.01}]}]},
  "g1/y": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"y.txt": "y\n"}, "usage": [{"cost_usd": 0.1}]}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}, "usage": [{"cost_usd": 0.01}]}]}
}}`

// liveConfigToml is the repo's config: an attempt of a task of size M needs $12.
func liveConfigToml(worktrees string, maxParallel int, taskUSD string) string {
	return `check_cmd = "true"
max_attempts = 1
max_parallel = ` + strconv.Itoa(maxParallel) + `
publish = "manual"
worktree_root = "` + worktrees + `"
[runner]
kind = "fake"
fake_script = "script.json"
[budget]
verifier_share = 0.1
[budget.size.S]
attempt = { usd = 1.0 }
[budget.size.M]
attempt = { usd = 12.0 }
[budget.task]
usd = ` + taskUSD + `
`
}

// liveConfigRepo makes a repo with goal g1 of liveConfigPlan approved; xSize is x's size.
func liveConfigRepo(t *testing.T, xSize string, maxParallel int, taskUSD string) (root, worktrees string) {
	t.Helper()
	root, worktrees = gitRepo(t), t.TempDir()
	ctx := context.Background()
	if _, err := gitx.Run(ctx, root, "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	liveConfigWrite(t, root, liveConfigToml(worktrees, maxParallel, taskUSD))
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(liveConfigScript), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	plan := strings.ReplaceAll(liveConfigPlan, "%XSIZE%", xSize)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, plan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	return root, worktrees
}

// liveConfigWrite replaces the repo's config file at once (a rename), with a modification
// time an hour ahead, so a reload never reads half a file and always sees the change.
func liveConfigWrite(t *testing.T, root, content string) {
	t.Helper()
	path := project.PathsAt(root).Config
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		t.Error(err)
		return
	}
	ahead := time.Now().Add(time.Hour)
	if err := os.Chtimes(tmp, ahead, ahead); err != nil {
		t.Error(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Error(err)
	}
}

// liveConfigRunner calls before with each agent request before running it.
type liveConfigRunner struct {
	inner  runner.Runner
	before func(req runner.Request)
}

func (r liveConfigRunner) Name() string { return r.inner.Name() }
func (r liveConfigRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	r.before(req)
	return r.inner.Run(ctx, req)
}

// liveConfigHook makes the run's agents call before first. Not parallel: it replaces
// newRunnersFn.
func liveConfigHook(t *testing.T, before func(req runner.Request)) {
	t.Helper()
	orig := newRunnersFn
	newRunnersFn = func(cfg config.Config, paths project.Paths, h host.Host) (runner.Runner, map[runner.Role][]string, error) {
		r, allow, err := orig(cfg, paths, h)
		if err != nil {
			return nil, nil, err
		}
		return liveConfigRunner{inner: r, before: before}, allow, nil
	}
	t.Cleanup(func() { newRunnersFn = orig })
}

// liveConfigRun runs `mill run g1` in root with a millisecond scheduler poll.
func liveConfigRun(t *testing.T, root string) result {
	t.Helper()
	return runEnv(t, root, Env{SchedulerPoll: time.Millisecond}, "run", "g1")
}

func liveConfigStatus(t *testing.T, root, id string) store.Task {
	t.Helper()
	s := wrdStore(t, root)
	tk, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func TestLiveConfigTaskBudgetRaisedMidRunAppliesToTheNextTask(t *testing.T) {
	for _, raise := range []bool{false, true} {
		root, worktrees := liveConfigRepo(t, "M", 1, "8.0")
		var once sync.Once
		liveConfigHook(t, func(req runner.Request) {
			if raise && req.TaskID == "g1/s" && req.Role == runner.RoleImplementer {
				once.Do(func() { liveConfigWrite(t, root, liveConfigToml(worktrees, 1, "12.0")) })
			}
		})
		r := liveConfigRun(t, root)
		x := liveConfigStatus(t, root, "g1/x")
		reloaded := strings.Count(r.stdout, "config reloaded: budget.task apply to attempts started from now")
		if !raise {
			// With $8 the $12 attempt of x cannot start.
			if x.Status != store.TaskBlocked || !strings.Contains(x.Reason, "budget") || reloaded != 0 {
				t.Fatalf("x = %s (%s), %d reload lines, want blocked by the task budget\n%s\n%s", x.Status, x.Reason, reloaded, r.stdout, r.stderr)
			}
			continue
		}
		if x.Status != store.TaskVerified || reloaded != 1 {
			t.Fatalf("x = %s (%s), %d reload lines, want verified and 1 line\n%s\n%s", x.Status, x.Reason, reloaded, r.stdout, r.stderr)
		}
		if s := liveConfigStatus(t, root, "g1/s"); s.Status != store.TaskVerified {
			t.Fatalf("s = %s (%s)\n%s", s.Status, s.Reason, r.stdout)
		}
	}
}

func TestLiveConfigBrokenFileKeepsTheOldConfigAndWarnsOnce(t *testing.T) {
	root, _ := liveConfigRepo(t, "S", 1, "8.0")
	var once sync.Once
	liveConfigHook(t, func(req runner.Request) {
		if req.TaskID == "g1/s" && req.Role == runner.RoleImplementer {
			once.Do(func() { liveConfigWrite(t, root, "max_parallel = [broken\n") })
		}
	})
	r := liveConfigRun(t, root)
	for _, id := range []string{"g1/s", "g1/x", "g1/y"} {
		if tk := liveConfigStatus(t, root, id); tk.Status != store.TaskVerified {
			t.Fatalf("%s = %s (%s), want verified with the old config\n%s\n%s", id, tk.Status, tk.Reason, r.stdout, r.stderr)
		}
	}
	all := r.stdout + r.stderr
	if n := strings.Count(all, "failed to load, keeping the previous config"); n != 1 {
		t.Fatalf("%d warning lines, want 1\n%s", n, all)
	}
	if strings.Contains(all, "config reloaded") {
		t.Fatalf("a broken file reported a reload\n%s", all)
	}
}

func TestLiveConfigFixedKeyChangeKeepsTheOldValueAndPrintsOneLine(t *testing.T) {
	root, worktrees := liveConfigRepo(t, "S", 1, "8.0")
	var once sync.Once
	liveConfigHook(t, func(req runner.Request) {
		if req.TaskID == "g1/s" && req.Role == runner.RoleImplementer {
			once.Do(func() {
				liveConfigWrite(t, root, `base_branch = "trunk"`+"\n"+liveConfigToml(worktrees, 1, "8.0"))
			})
		}
	})
	r := liveConfigRun(t, root)
	for _, id := range []string{"g1/s", "g1/x", "g1/y"} {
		if tk := liveConfigStatus(t, root, id); tk.Status != store.TaskVerified {
			t.Fatalf("%s = %s (%s), want verified on the old base branch\n%s\n%s", id, tk.Status, tk.Reason, r.stdout, r.stderr)
		}
	}
	all := r.stdout + r.stderr
	if n := strings.Count(all, "config: base_branch change only after mill restarts; keeping the old values"); n != 1 {
		t.Fatalf("%d fixed-key lines, want 1\n%s", n, all)
	}
}

func TestLiveConfigRunnerKindChangeKeepsTheRunsRunnerAndPrintsOneLine(t *testing.T) {
	root, worktrees := liveConfigRepo(t, "S", 1, "8.0")
	codex := strings.Replace(liveConfigToml(worktrees, 1, "8.0"), "[budget]",
		"[runner.roles]\nimplementer = \"codex\"\nverifier = \"codex\"\n[runner.codex.models]\nimplementer = \"gpt-impl\"\nverifier = \"gpt-ver\"\n[budget]", 1)
	var once sync.Once
	var mu sync.Mutex
	var models []string
	liveConfigHook(t, func(req runner.Request) {
		mu.Lock()
		models = append(models, req.TaskID+" "+req.Model)
		mu.Unlock()
		if req.TaskID == "g1/s" && req.Role == runner.RoleImplementer {
			once.Do(func() { liveConfigWrite(t, root, codex) })
		}
	})
	r := liveConfigRun(t, root)
	all := r.stdout + r.stderr
	for _, id := range []string{"g1/s", "g1/x", "g1/y"} {
		if tk := liveConfigStatus(t, root, id); tk.Status != store.TaskVerified {
			t.Fatalf("%s = %s (%s), want verified on the run's own runner\n%s", id, tk.Status, tk.Reason, all)
		}
	}
	if n := strings.Count(all, "config: runner.roles change only after mill restarts; keeping the old values"); n != 1 {
		t.Fatalf("%d fixed runner lines, want 1\n%s", n, all)
	}
	if strings.Contains(all, "runner.roles apply") {
		t.Fatalf("the run reported runner.roles as applied\n%s", all)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, m := range models {
		if strings.Contains(m, "gpt-") {
			t.Fatalf("an agent of the fake runner got a codex model: %q (all %q)", m, models)
		}
	}
}

func TestLiveConfigRaisedMaxParallelStartsMoreAgents(t *testing.T) {
	root, worktrees := liveConfigRepo(t, "S", 1, "8.0")
	var once sync.Once
	started := map[string]chan struct{}{"g1/x": make(chan struct{}), "g1/y": make(chan struct{})}
	other := map[string]string{"g1/x": "g1/y", "g1/y": "g1/x"}
	var mu sync.Mutex
	together := 0
	hang := testenv.HangContext(t)
	liveConfigHook(t, func(req runner.Request) {
		if req.Role != runner.RoleImplementer {
			return
		}
		if req.TaskID == "g1/s" {
			once.Do(func() { liveConfigWrite(t, root, liveConfigToml(worktrees, 2, "8.0")) })
			return
		}
		// x and y each wait for the other's implementer: both run at once only with two
		// agent slots.
		close(started[req.TaskID])
		select {
		case <-started[other[req.TaskID]]:
			mu.Lock()
			together++
			mu.Unlock()
		case <-hang.Done(): // only a hung run gets here; the count below then names it
		}
	})
	r := liveConfigRun(t, root)
	if together != 2 {
		t.Fatalf("x and y ran their agents at once %d times, want 2\n%s\n%s", together, r.stdout, r.stderr)
	}
	if !strings.Contains(r.stdout, "config reloaded: max_parallel") {
		t.Fatalf("no reload line\n%s", r.stdout)
	}
}

func TestLiveConfigWatchKeeperPassTakesTheRunsCurrentConfig(t *testing.T) {
	root, worktrees := liveConfigRepo(t, "S", 1, "8.0")
	liveConfigWrite(t, root, "max_parallel = [broken\n")
	asked := 0
	env := Env{Stdout: &strings.Builder{}, Stderr: &strings.Builder{}, Dir: root,
		liveConfig: func() config.Config {
			asked++
			return config.Config{MaxParallel: 3, WorktreeRoot: worktrees}
		}}
	_, cfg, s, err := openKeepProject(context.Background(), env)
	if err != nil {
		t.Fatalf("a keeper pass of a run with a broken file failed to open: %v", err)
	}
	defer s.Close()
	if asked != 1 || cfg.MaxParallel != 3 {
		t.Fatalf("asked %d times, max_parallel %d: want the run's current config, asked once", asked, cfg.MaxParallel)
	}
}

// loadHigh is a probe that always reports a load above any limit; read is set at each reading
// once armed is.
type loadHigh struct {
	sysload.Probe
	armed, read *atomic.Bool
}

func (l loadHigh) Load1() (float64, error) {
	if l.armed.Load() {
		l.read.Store(true)
	}
	return 99, nil
}

// TestRunMoveGateReadsReloadedMaxLoad: the gate of a move before publish waits for the load; it
// proceeds once gate_max_load = 0 is written to the config. Not parallel: it sets runMoveHook,
// publish.LoadWaitSystem and publish.DefaultLoadPoll, which every run reads.
func TestRunMoveGateReadsReloadedMaxLoad(t *testing.T) {
	t.Setenv(config.MaxLoadEnv, "") // the config's limit applies, not TestMain's override
	origSystem, origPoll := publish.LoadWaitSystem, publish.DefaultLoadPoll
	var armed, read atomic.Bool
	publish.LoadWaitSystem = func() sysload.Probe {
		return loadHigh{sysload.NewFake(0, sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30}, 4), &armed, &read}
	}
	publish.DefaultLoadPoll = time.Millisecond
	t.Cleanup(func() { publish.LoadWaitSystem, publish.DefaultLoadPoll = origSystem, origPoll })
	t.Cleanup(func() { runMoveHook = nil }) // after the run ended (cleanups run last first)

	g := newGates(t)
	script := schedScript(map[string]string{"g1/p": "p.txt", "g1/c": "c.txt"})
	root, bare := ramRepo(t, g, script, "max_parallel = 2\nmax_parallel_gates = 2\nmax_in_flight = 2\n")
	base, err := os.ReadFile(project.PathsAt(root).Config)
	if err != nil {
		t.Fatal(err)
	}
	withLoad := func(settings string) { liveConfigWrite(t, root, settings+string(base)) }
	withLoad("gate_max_load = 0\n") // no gate of the run waits until the move
	// The move's gate starts after the config sets a limit the machine exceeds.
	runMoveHook = func(id string) error {
		if id == "g1/c" {
			withLoad("gate_max_load = 1\n")
			armed.Store(true)
		}
		return nil
	}
	s := openTestStore(t, root)
	r, parked := ramStart(t, root, g, s)
	// A commit on the forge's main changes the tree c is moved onto, so its gate runs again.
	f := forge(t, bare)
	gitC(t, f, "pull", "-q", "--ff-only", "origin", "main")
	forgeCommit(t, f, "other.txt", "forge\n", "unrelated commit")
	ramLandParent(t, s, r, f, parked, false)
	g.release(t, "g1-c")
	// The run started with gate_max_load = 0: from the move on, only a gate that reads the
	// current config probes the load.
	waitSched(t, r, "the move's gate to wait for the load", func() bool {
		return read.Load()
	})
	if st, _ := statusOf(t, s, "g1/c"); st == store.TaskPublished {
		t.Fatalf("g1/c published while the load was above gate_max_load\n%s", r.stdout)
	}
	withLoad("gate_max_load = 0\n")
	waitStatus(t, s, r, "g1/c", store.TaskPublished)
	if want := "g1/c: waiting for load (99.00 > gate_max_load 1)"; !strings.Contains(r.stdout.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, r.stdout)
	}
	if want := "config reloaded: gate_max_load applies to gates waiting or started from now"; !strings.Contains(r.stdout.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, r.stdout)
	}
}
