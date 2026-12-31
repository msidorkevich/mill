package pipeline

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/sysload"
)

// stepClock is a clock that moves on by step at every reading and never on its own, so a load
// wait lasts as long as its readings say, however slow the machine.
type stepClock struct {
	mu   sync.Mutex
	now  time.Time
	step time.Duration
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now
	c.now = c.now.Add(c.step)
	return now
}

// loadWaitSetup is a one-task pipeline whose load probe reports loads in turn (the last one
// repeats), with gate_max_load maxLoad, gate_load_wait wait and millisecond load polls. Its
// clock stands still: a wait times out only when a test moves the clock.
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
	e.p.Now = (&stepClock{now: time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)}).Now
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
	// The gate is then queued: the task waits for its gate command in PhaseGateWait.
	wait, run := loadWaitIndex(phases, store.PhaseLoadWait), loadWaitIndex(phases, store.PhaseGateWait)
	if wait < 0 || run < wait {
		t.Fatalf("task phases = %q, want %q and then %q", phases, store.PhaseLoadWait, store.PhaseGateWait)
	}
	log := e.out.String()
	line := "hello a1 gate      waiting for load (9.50 > gate_max_load 2)"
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
	e := loadWaitSetup(t, 2, time.Minute, 50)
	e.p.Now = (&stepClock{now: time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC), step: 20 * time.Second}).Now
	out := e.run(t, "hello")
	if out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v, want verified\n%s", out, e.out)
	}
	log := e.out.String()
	if !strings.Contains(log, "waiting for load (50.00 > gate_max_load 2)") ||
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

// clockedLoad is a load probe whose every reading advances the injected clock by a minute:
// the load is high until dropAt minutes have passed (never when dropAt is 0), then 1. At
// each reading it calls seen with the minutes passed.
type clockedLoad struct {
	mu     sync.Mutex
	start  time.Time
	now    time.Time
	dropAt time.Duration
	seen   func(passed time.Duration)
}

func (c *clockedLoad) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clockedLoad) Load1() (float64, error) {
	c.mu.Lock()
	c.now = c.now.Add(time.Minute)
	passed := c.now.Sub(c.start)
	c.mu.Unlock()
	if c.seen != nil {
		c.seen(passed)
	}
	if c.dropAt > 0 && passed >= c.dropAt {
		return 1, nil
	}
	return 9.5, nil
}

func (c *clockedLoad) Memory() (sysload.Memory, error) {
	return sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30}, nil
}

func (c *clockedLoad) CPUs() int { return 4 }

// clockedLoadSetup is loadWaitSetup with the default gate_load_wait and a clockedLoad probe
// that is also the pipeline's clock.
func clockedLoadSetup(t *testing.T, dropAt time.Duration) (*env, *clockedLoad) {
	t.Helper()
	e := loadWaitSetup(t, 2, config.GateLoadWait, 9.5)
	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	probe := &clockedLoad{start: start, now: start, dropAt: dropAt}
	e.p.LoadProbe = probe
	e.p.Now = probe.Now
	return e, probe
}

func TestLoadWaitHoldsTheGateBeyondFiveMinutesOfHighLoad(t *testing.T) {
	e, probe := clockedLoadSetup(t, 8*time.Minute)
	var mu sync.Mutex
	var waitingAt []time.Duration // when the task was seen waiting with its reason
	probe.seen = func(passed time.Duration) {
		tk, err := e.p.Store.GetTask(context.Background(), "hello")
		if err != nil {
			t.Error(err)
			return
		}
		if tk.Phase == store.PhaseGate {
			if passed < 8*time.Minute {
				t.Errorf("the gate started after %s of high load, want it to wait for the load to drop at 8m", passed)
			}
			return
		}
		if tk.Phase == store.PhaseLoadWait {
			if want := "waiting for load (9.50 > gate_max_load 2)"; tk.Reason != want {
				t.Errorf("reason while waiting = %q, want %q", tk.Reason, want)
			}
			mu.Lock()
			waitingAt = append(waitingAt, passed)
			mu.Unlock()
		}
	}
	out := e.run(t, "hello")
	if out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v, want verified\n%s", out, e.out)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(waitingAt) == 0 || waitingAt[len(waitingAt)-1] < 6*time.Minute {
		t.Fatalf("task seen waiting at %v, want still waiting after 5 minutes of high load", waitingAt)
	}
	log := e.out.String()
	if strings.Contains(log, "starting anyway") {
		t.Fatalf("the wait timed out although the load dropped:\n%s", log)
	}
	line := "hello a1 gate      waiting for load (9.50 > gate_max_load 2)"
	if i, j := strings.Index(log, line), strings.Index(log, "hello a1 gate      ok"); i < 0 || j < i {
		t.Fatalf("log lacks %q followed by the gate:\n%s", line, log)
	}
	tk, err := e.p.Store.GetTask(context.Background(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(tk.Reason, "waiting for load") {
		t.Fatalf("reason after the gate = %q, want the load wait cleared", tk.Reason)
	}
}

func TestLoadWaitStartsTheGateAfterSixtyMinutesOfHighLoad(t *testing.T) {
	e, _ := clockedLoadSetup(t, 0)
	out := e.run(t, "hello")
	if out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v, want verified\n%s", out, e.out)
	}
	log := e.out.String()
	for _, want := range []string{
		"hello a1 gate      waiting for load (9.50 > gate_max_load 2)",
		"gate: load 9.50 is still above gate_max_load 2 after waiting 1h0m0s; starting anyway",
		"hello a1 gate      ok",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("log lacks %q:\n%s", want, log)
		}
	}
}
