package pipeline

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/sysload"
)

// loadWaitSetup is a one-task pipeline whose load probe reports loads in turn (the last one
// repeats), with gate_max_load maxLoad, gate_load_wait wait and millisecond load polls.
func loadWaitSetup(t *testing.T, maxLoad float64, wait time.Duration, loads ...float64) *env {
	t.Helper()
	t.Setenv(config.MaxLoadEnv, "") // the explicit limit applies, not TestMain's override
	e := setup(t, `grep -q hello hello.txt`, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, func(c *config.Config) {
		c.GateMaxLoad = &maxLoad
		c.GateLoadWait = config.Duration{Duration: wait}
	})
	fake := sysload.NewFake(0, sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30}, 4)
	fake.Loads = loads
	e.p.LoadProbe = fake
	e.p.LoadPoll = time.Millisecond
	e.task(t, "hello")
	return e
}

// loadWaitPhases lists the phases of the task's task-status events, in order.
func loadWaitPhases(t *testing.T, e *env, id string) []string {
	t.Helper()
	evs, err := e.p.Store.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var phases []string
	for _, ev := range evs {
		if ev.Kind != "task-status" {
			continue
		}
		var d struct{ Phase string }
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		phases = append(phases, d.Phase)
	}
	return phases
}

// loadWaitIndex is the index of the first phase equal to want, or -1.
func loadWaitIndex(phases []string, want string) int {
	for i, p := range phases {
		if p == want {
			return i
		}
	}
	return -1
}

func TestLoadWaitHoldsTheGateUntilTheLoadDrops(t *testing.T) {
	e := loadWaitSetup(t, 2, time.Minute, 9.5, 9.5, 1)
	out := e.run(t, "hello")
	if out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v, want verified\n%s", out, e.out)
	}
	phases := loadWaitPhases(t, e, "hello")
	wait, run := loadWaitIndex(phases, store.PhaseLoadWait), loadWaitIndex(phases, store.PhaseGate)
	if wait < 0 || run < wait {
		t.Fatalf("task phases = %q, want %q and then %q", phases, store.PhaseLoadWait, store.PhaseGate)
	}
	log := e.out.String()
	line := "hello a1 gate      waiting for load (1m load 9.50 > gate_max_load 2)"
	if !strings.Contains(log, line) {
		t.Fatalf("log lacks %q:\n%s", line, log)
	}
	if i, j := strings.Index(log, line), strings.Index(log, "hello a1 gate      ok"); j < i {
		t.Fatalf("the gate did not run after the wait:\n%s", log)
	}
	if strings.Contains(log, "starting anyway") {
		t.Fatalf("the wait timed out although the load dropped:\n%s", log)
	}
	// The gate log records the load and swap at the start of the command.
	logs, _ := filepath.Glob(filepath.Join(e.p.Paths.Runs, "hello", "a1", "gate-*.log"))
	if len(logs) == 0 {
		t.Fatalf("no gate log in %s", filepath.Join(e.p.Paths.Runs, "hello", "a1"))
	}
	b, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(b), gate.LoadLinePrefix) {
		t.Fatalf("gate log %s does not start with the load line:\n%s", logs[0], b)
	}
}

func TestLoadWaitTimesOutAndRunsTheGate(t *testing.T) {
	e := loadWaitSetup(t, 2, 5*time.Millisecond, 50)
	out := e.run(t, "hello")
	if out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v, want verified\n%s", out, e.out)
	}
	log := e.out.String()
	if !strings.Contains(log, "waiting for load (1m load 50.00 > gate_max_load 2)") ||
		!strings.Contains(log, "starting anyway") || !strings.Contains(log, "hello a1 gate      ok") {
		t.Fatalf("log lacks the wait, its timeout or the gate:\n%s", log)
	}
}

func TestLoadWaitZeroMaxLoadNeverWaits(t *testing.T) {
	e := loadWaitSetup(t, 0, time.Minute, 1000)
	out := e.run(t, "hello")
	if out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v, want verified\n%s", out, e.out)
	}
	if phases := loadWaitPhases(t, e, "hello"); loadWaitIndex(phases, store.PhaseLoadWait) >= 0 {
		t.Fatalf("task phases = %q, want no %q with gate_max_load = 0", phases, store.PhaseLoadWait)
	}
	if strings.Contains(e.out.String(), "waiting for load") {
		t.Fatalf("gate_max_load = 0 waited for the load:\n%s", e.out)
	}
}

func TestLoadWaitOverrideZeroRunsTheGateUnderHighLoad(t *testing.T) {
	e := loadWaitSetup(t, 2, time.Minute, 1000)
	e.p.Cfg.GateMaxLoad = nil // unset: 2 x CPUs, far below the fake load
	t.Setenv(config.MaxLoadEnv, "0")

	if out := e.run(t, "hello"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v, want verified\n%s", out, e.out)
	}
	if phases := loadWaitPhases(t, e, "hello"); loadWaitIndex(phases, store.PhaseLoadWait) >= 0 {
		t.Fatalf("task phases = %q, want no %q with %s=0", phases, store.PhaseLoadWait, config.MaxLoadEnv)
	}
	if strings.Contains(e.out.String(), "waiting for load") {
		t.Fatalf("%s=0 waited for the load:\n%s", config.MaxLoadEnv, e.out)
	}
}
