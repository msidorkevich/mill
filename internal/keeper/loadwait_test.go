package keeper

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/sysload"
)

// loadWaitIdle is the probe of every gate of this package's tests that sets none: an idle
// machine, so that no gate waits on the load of the machine running the tests. The
// load-wait tests set their own probe.
func loadWaitIdle() sysload.Probe {
	return sysload.NewFake(0, sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30}, 4)
}

func init() { publish.LoadWaitSystem = loadWaitIdle }

// loadWaitCombined runs a combined check of two branches with the fake loads in turn (the
// last repeats) and gate_max_load maxLoad.
func loadWaitCombined(t *testing.T, maxLoad float64, loads ...float64) (*combinedEnv, CombinedResult) {
	t.Helper()
	t.Setenv(config.MaxLoadEnv, "") // the explicit limit applies, not TestMain's override
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	e.o.Cfg.GateMaxLoad = &maxLoad
	e.o.Cfg.GateLoadWait = config.Duration{Duration: time.Minute}
	fake := sysload.NewFake(0, sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30}, 4)
	fake.Loads = loads
	e.o.LoadProbe, e.o.LoadPoll = fake, time.Millisecond
	res, err := Combined(context.Background(), e.o)
	if err != nil || !res.Ran || !res.Passed {
		t.Fatalf("Combined = %+v, %v\n%s", res, err, e.out)
	}
	return e, res
}

func TestLoadWaitCombinedCheckWaitsForTheLoadThenRuns(t *testing.T) {
	e, _ := loadWaitCombined(t, 2, 9.5, 9.5, 1)
	if want := "combined check: waiting for load (9.50 > gate_max_load 2)"; !strings.Contains(e.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, e.out)
	}
	logs, _ := filepath.Glob(filepath.Join(e.o.Paths.Runs, "*", "*", "probe-1", "*.log"))
	if len(logs) == 0 {
		logs, _ = filepath.Glob(filepath.Join(e.o.Paths.Runs, "*", "probe-1", "*.log"))
	}
	if len(logs) == 0 {
		t.Fatalf("no probe gate log under %s", e.o.Paths.Runs)
	}
	b, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(b), gate.LoadLinePrefix) {
		t.Fatalf("gate log does not start with the load line:\n%s", b)
	}
}

func TestLoadWaitCombinedCheckZeroMaxLoadNeverWaits(t *testing.T) {
	e, _ := loadWaitCombined(t, 0, 1000)
	if strings.Contains(e.out.String(), "waiting for load") {
		t.Fatalf("gate_max_load = 0 waited:\n%s", e.out)
	}
}

// claimWatchProbe is a load probe that, at each reading, records the claim activities of the
// claimed tasks before it reads the wrapped probe.
type claimWatchProbe struct {
	sysload.Probe
	t     *testing.T
	store *store.Store

	mu   sync.Mutex
	seen [][]string // the sorted claim activities at each reading
}

func (p *claimWatchProbe) Load1() (float64, error) {
	claims, err := p.store.ClaimedTasks(context.Background())
	if err != nil {
		p.t.Error(err)
	}
	var acts []string
	for _, c := range claims {
		acts = append(acts, c.Activity)
	}
	slices.Sort(acts)
	p.mu.Lock()
	p.seen = append(p.seen, acts)
	p.mu.Unlock()
	return p.Probe.Load1()
}

func TestLoadWaitCombinedCheckShowsTheWaitOnTheClaims(t *testing.T) {
	t.Setenv(config.MaxLoadEnv, "")
	maxLoad := 2.0
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	e.o.Cfg.GateMaxLoad = &maxLoad
	e.o.Cfg.GateLoadWait = config.Duration{Duration: time.Minute}
	fake := sysload.NewFake(0, sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30}, 4)
	fake.Loads = []float64{9.5, 9.5, 1}
	// A second handle on the database reads every claim as alive: the claimer's command is
	// not this test binary's.
	watch, err := store.Open(context.Background(), e.o.Paths.DB, store.Options{ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { watch.Close() })
	probe := &claimWatchProbe{Probe: fake, t: t, store: watch}
	e.o.LoadProbe, e.o.LoadPoll = probe, time.Millisecond
	res, err := Combined(context.Background(), e.o)
	if err != nil || !res.Ran || !res.Passed {
		t.Fatalf("Combined = %+v, %v\n%s", res, err, e.out)
	}
	probe.mu.Lock()
	defer probe.mu.Unlock()
	// Reading 1 starts the wait, 2 sees the wait on both claims, 3 ends it, and the reading of
	// the gate log's load line sees the combined check again.
	if len(probe.seen) < 4 {
		t.Fatalf("load read %d times, want at least 4: %q", len(probe.seen), probe.seen)
	}
	if got, want := probe.seen[1], []string{store.PhaseLoadWait, store.PhaseLoadWait}; !slices.Equal(got, want) {
		t.Fatalf("claim activities while waiting = %q, want %q (all %q)", got, want, probe.seen)
	}
	last := probe.seen[len(probe.seen)-1]
	if len(last) != 2 || !strings.HasSuffix(last[0], ": combined check") || !strings.HasSuffix(last[1], ": combined check") {
		t.Fatalf("claim activities once the gate started = %q, want the combined check", last)
	}
}

// switchingProbe reads a load above any limit and, at its n-th reading, switches the live
// config to gate_max_load = 0.
type switchingProbe struct {
	sysload.Probe
	n       int
	mu      sync.Mutex
	reads   int
	switch0 func()
}

func (p *switchingProbe) Load1() (float64, error) {
	p.mu.Lock()
	p.reads++
	if p.reads == p.n {
		p.switch0()
	}
	p.mu.Unlock()
	return p.Probe.Load1()
}

func TestCombinedLoadWaitReadsLiveConfig(t *testing.T) {
	t.Setenv(config.MaxLoadEnv, "")
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	var mu sync.Mutex
	maxLoad := 2.0
	e.o.Cfg.GateMaxLoad = &maxLoad // the stale startup value; the live config wins
	e.o.Config = func() config.Config {
		mu.Lock()
		defer mu.Unlock()
		cfg := e.o.Cfg
		m := maxLoad
		cfg.GateMaxLoad = &m
		cfg.GateLoadWait = config.Duration{Duration: time.Hour}
		return cfg
	}
	fake := sysload.NewFake(0, sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30}, 4)
	fake.Loads = []float64{9.5}
	e.o.LoadProbe = &switchingProbe{Probe: fake, n: 3, switch0: func() {
		mu.Lock()
		maxLoad = 0
		mu.Unlock()
	}}
	e.o.LoadPoll = time.Millisecond
	res, err := Combined(context.Background(), e.o)
	if err != nil || !res.Ran || !res.Passed {
		t.Fatalf("Combined = %+v, %v\n%s", res, err, e.out)
	}
	out := e.out.String()
	if !strings.Contains(out, "waiting for load (9.50 > gate_max_load 2)") {
		t.Fatalf("the combined check never waited for the load:\n%s", out)
	}
	if strings.Contains(out, "starting anyway") {
		t.Fatalf("the wait timed out instead of ending on the live gate_max_load = 0:\n%s", out)
	}
}
