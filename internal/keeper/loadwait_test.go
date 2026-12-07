package keeper

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/publish"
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
	if want := "combined check: waiting for load (1m load 9.50 > gate_max_load 2)"; !strings.Contains(e.out.String(), want) {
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
