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

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/power"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// batlPlan is goal g1: three independent tasks a, b and c.
const batlPlan = `{
  "goal": "Battery",
  "assumptions": [],
  "tasks": [
    {"id": "a", "title": "A", "kind": "implement", "spec": "write a.txt", "acceptance": ["a.txt exists"],
     "checks": ["test -f a.txt"], "owns": ["a.txt"], "depends_on": [], "size": "S"},
    {"id": "b", "title": "B", "kind": "implement", "spec": "write b.txt", "acceptance": ["b.txt exists"],
     "checks": ["test -f b.txt"], "owns": ["b.txt"], "depends_on": [], "size": "S"},
    {"id": "c", "title": "C", "kind": "implement", "spec": "write c.txt", "acceptance": ["c.txt exists"],
     "checks": ["test -f c.txt"], "owns": ["c.txt"], "depends_on": [], "size": "S"}
  ]
}`

// batlScript passes each task at its first attempt.
const batlScript = `{"tasks": {
  "g1/a": {"implementer": [{"output": {"summary": "a", "files_changed": [], "notes": ""}, "files": {"a.txt": "a\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g1/b": {"implementer": [{"output": {"summary": "b", "files_changed": [], "notes": ""}, "files": {"b.txt": "b\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g1/c": {"implementer": [{"output": {"summary": "c", "files_changed": [], "notes": ""}, "files": {"c.txt": "c\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}
}}`

// batlProbe is a power probe the test switches while the run reads it.
type batlProbe struct {
	mu sync.Mutex
	st power.State
}

func (p *batlProbe) State() (power.State, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.st, nil
}

func (p *batlProbe) set(st power.State) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.st = st
}

func batlBattery(level int) power.State { return power.State{OnBattery: true, Level: level} }

var batlAC = power.State{Level: 100}

// batlRepo makes a repo with goal g1 of batlPlan approved, max_parallel 3 and
// max_parallel_gates 3. With oneGate its gate fails when another gate of the run runs at the
// same time.
func batlRepo(t *testing.T, batteryMode, oneGate bool) string {
	t.Helper()
	root, worktrees := gitRepo(t), t.TempDir()
	ctx := context.Background()
	if _, err := gitx.Run(ctx, root, "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	gate := "true"
	if oneGate {
		lock := filepath.Join(t.TempDir(), "gate-lock")
		gate = "mkdir " + testenv.Quote(lock) + " && rmdir " + testenv.Quote(lock)
	}
	liveConfigWrite(t, root, `check_cmd = "`+gate+`"
max_attempts = 1
max_parallel = 3
max_parallel_gates = 3
battery_mode = `+strconv.FormatBool(batteryMode)+`
battery_min_level = 20
publish = "manual"
worktree_root = "`+worktrees+`"
[runner]
kind = "fake"
fake_script = "script.json"
`)
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(batlScript), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "plan", "--file", writePlan(t, batlPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	return root
}

// batlAgents counts the agents running at once and the most that ever did.
type batlAgents struct {
	mu            sync.Mutex
	running, most int
}

func (a *batlAgents) begin() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.running++
	a.most = max(a.most, a.running)
}

func (a *batlAgents) end() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.running--
}

// batlHook makes every agent of the run call before first and counts the agents running
// at once in agents. Not parallel: it replaces newRunnersFn.
func batlHook(t *testing.T, agents *batlAgents, before func(req runner.Request)) {
	t.Helper()
	liveConfigHook(t, func(req runner.Request) {
		agents.begin()
		defer agents.end()
		before(req)
	})
}

// batlRun runs `mill run g1` in root with probe and a millisecond scheduler poll.
func batlRun(t *testing.T, root string, probe power.Probe) result {
	t.Helper()
	return runEnv(t, root, Env{SchedulerPoll: time.Millisecond, PowerProbe: probe}, "run", "g1")
}

func batlAllVerified(t *testing.T, root string, r result) {
	t.Helper()
	for _, id := range []string{"g1/a", "g1/b", "g1/c"} {
		if st := liveConfigStatus(t, root, id).Status; st != store.TaskVerified {
			t.Fatalf("%s is %s, want verified\n%s\n%s", id, st, r.stdout, r.stderr)
		}
	}
}

// batlImplementersTogether makes the implementers of a, b and c each wait for the other
// two: the run passes only when three agents run at once. onFirst runs in the first one.
func batlImplementersTogether(t *testing.T, onFirst func()) (before func(req runner.Request), together *atomic.Int32) {
	hang := testenv.HangContext(t)
	started := map[string]chan struct{}{"g1/a": make(chan struct{}), "g1/b": make(chan struct{}), "g1/c": make(chan struct{})}
	var once sync.Once
	together = &atomic.Int32{}
	return func(req runner.Request) {
		if req.Role != runner.RoleImplementer {
			return
		}
		once.Do(onFirst)
		close(started[req.TaskID])
		for id, ch := range started {
			if id == req.TaskID {
				continue
			}
			select {
			case <-ch:
			case <-hang.Done(): // only a hung run gets here; the count then names it
				return
			}
		}
		together.Add(1)
	}, together
}

func TestBatteryModeRunsOneAgentAndOneGateAtOnceOnBattery(t *testing.T) {
	root := batlRepo(t, true, true)
	agents := &batlAgents{}
	batlHook(t, agents, func(runner.Request) {})
	r := batlRun(t, root, &batlProbe{st: batlBattery(50)})
	batlAllVerified(t, root, r)
	if agents.most != 1 {
		t.Fatalf("%d agents ran at once on battery, want 1\n%s", agents.most, r.stdout)
	}
	line := "battery: on battery at 50%: one agent and one gate at a time"
	if n := strings.Count(r.stdout, line); n != 1 {
		t.Fatalf("%q printed %d times, want once\n%s", line, n, r.stdout)
	}
}

func TestBatteryBackOnPowerRestoresConfiguredLimitsWithoutRestart(t *testing.T) {
	root := batlRepo(t, true, false)
	probe := &batlProbe{st: batlBattery(50)}
	agents := &batlAgents{}
	var firstAlone atomic.Bool
	before, together := batlImplementersTogether(t, func() {
		// The first agent runs alone on battery; back on power the other two join it.
		agents.mu.Lock()
		firstAlone.Store(agents.running == 1)
		agents.mu.Unlock()
		probe.set(batlAC)
	})
	batlHook(t, agents, before)
	r := batlRun(t, root, probe)
	batlAllVerified(t, root, r)
	if !firstAlone.Load() {
		t.Fatalf("the first agent did not run alone on battery\n%s", r.stdout)
	}
	if n := together.Load(); n != 3 {
		t.Fatalf("%d implementers ran together back on power, want 3\n%s", n, r.stdout)
	}
	for _, line := range []string{"battery: on battery at 50%: one agent and one gate at a time", "battery: on power: no limits"} {
		if n := strings.Count(r.stdout, line); n != 1 {
			t.Fatalf("%q printed %d times, want once\n%s", line, n, r.stdout)
		}
	}
}

func TestBatteryBelowMinLevelHoldsNewAgentsAndGatesRunningOnesFinish(t *testing.T) {
	root := batlRepo(t, true, false)
	probe := &batlProbe{st: batlBattery(50)}
	agents := &batlAgents{}
	var held atomic.Bool
	var first sync.Once
	firstID := make(chan string, 1)
	var startedWhileHeld atomic.Int32
	batlHook(t, agents, func(req runner.Request) {
		if held.Load() {
			startedWhileHeld.Add(1)
		}
		first.Do(func() {
			// The running agent sees the battery drop below battery_min_level and finishes.
			probe.set(batlBattery(10))
			held.Store(true)
			firstID <- req.TaskID
		})
	})
	done, end := swuGo("mill run returned", func() result { return batlRun(t, root, probe) })
	id := testenv.ReceiveUntil(t, "the first agent", firstID, end)
	s := wrdStore(t, root)
	// The agent finished; its gate waits for the hold to end instead of starting.
	testenv.EventuallyUntil(t, "the first task's gate to wait for the battery", func() bool {
		tk, err := s.GetTask(context.Background(), id)
		return err == nil && tk.Phase == store.PhaseGateWait && strings.Contains(tk.Reason, "holding new work")
	}, end)
	if n := startedWhileHeld.Load(); n != 0 {
		t.Fatalf("%d agents started below battery_min_level", n)
	}
	held.Store(false)
	probe.set(batlAC)
	r := testenv.Receive(t, "the run to end", done)
	batlAllVerified(t, root, r)
	for _, line := range []string{"battery: on battery at 50%: one agent and one gate at a time",
		"battery: on battery at 10%, below 20%: holding new work", "battery: on power: no limits"} {
		if n := strings.Count(r.stdout, line); n != 1 {
			t.Fatalf("%q printed %d times, want once\n%s", line, n, r.stdout)
		}
	}
}

func TestBatteryModeOffKeepsConfiguredLimitsOnBattery(t *testing.T) {
	root := batlRepo(t, false, false)
	agents := &batlAgents{}
	before, together := batlImplementersTogether(t, func() {})
	batlHook(t, agents, before)
	r := batlRun(t, root, &batlProbe{st: batlBattery(5)})
	batlAllVerified(t, root, r)
	if n := together.Load(); n != 3 {
		t.Fatalf("%d implementers ran together with battery_mode = false, want 3\n%s", n, r.stdout)
	}
	if strings.Contains(r.stdout, "battery:") {
		t.Fatalf("battery line with battery_mode = false\n%s", r.stdout)
	}
}
