package publish

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/sysload"
)

// loadWaitIdle is the probe of every gate of this package's tests that sets none: an idle
// machine, so that no gate waits on the load of the machine running the tests. The
// load-wait tests set their own probe.
func loadWaitIdle() sysload.Probe {
	return sysload.NewFake(0, sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30}, 4)
}

func init() { LoadWaitSystem = loadWaitIdle }

// loadWaitRun runs the gate at the head with the fake loads in turn (the last repeats) and
// gate_max_load maxLoad. It returns the activities told, the progress lines and the gate logs.
func loadWaitRun(t *testing.T, maxLoad float64, loads ...float64) (steps []string, out string, logs []string) {
	t.Helper()
	t.Setenv(config.MaxLoadEnv, "") // the explicit limit applies, not TestMain's override
	ctx := context.Background()
	o, _, br := fixture(t)
	o.Cfg.GateMaxLoad = &maxLoad
	o.Cfg.GateLoadWait = config.Duration{Duration: time.Minute}
	fake := sysload.NewFake(0, sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30}, 4)
	fake.Loads = loads
	o.LoadProbe, o.LoadPoll = fake, time.Millisecond
	o.GateActivity = func(step string) error {
		steps = append(steps, step)
		return nil
	}
	var buf bytes.Buffer
	o.Out = &buf
	tk, err := o.Store.GetTask(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	g, err := GateAtHead(ctx, o, tk, br, "publish")
	if err != nil || !g.Passed {
		t.Fatalf("gate = passed %v, %v\n%s", g.Passed, err, &buf)
	}
	logs, _ = filepath.Glob(filepath.Join(o.Paths.Runs, "t1", "publish", "*.log"))
	return steps, buf.String(), logs
}

func TestLoadWaitPublishGateWaitsForTheLoadThenRuns(t *testing.T) {
	steps, out, logs := loadWaitRun(t, 2, 9.5, 9.5, 1)
	if got := strings.Join(steps, ","); got != "waiting for gate,waiting for load,gate" {
		t.Fatalf("gate activity = %q, want the slot wait, waiting for load, then gate", got)
	}
	if want := "t1: waiting for load (9.50 > gate_max_load 2)"; !strings.Contains(out, want) {
		t.Fatalf("output lacks %q:\n%s", want, out)
	}
	if len(logs) == 0 {
		t.Fatal("no gate log written")
	}
	b, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(b), gate.LoadLinePrefix) {
		t.Fatalf("gate log does not start with the load line:\n%s", b)
	}
}

func TestLoadWaitPublishGateZeroMaxLoadNeverWaits(t *testing.T) {
	steps, out, _ := loadWaitRun(t, 0, 1000)
	if got := strings.Join(steps, ","); got != "waiting for gate,gate" {
		t.Fatalf("gate activity = %q, want no load wait", got)
	}
	if strings.Contains(out, "waiting for load") {
		t.Fatalf("gate_max_load = 0 waited:\n%s", out)
	}
}

// TestPublishLoadWaitReadsLiveConfig: a gate waiting for the load ends on the poll after the
// live config sets gate_max_load = 0, though the options' own Cfg keeps the old limit.
func TestPublishLoadWaitReadsLiveConfig(t *testing.T) {
	t.Setenv(config.MaxLoadEnv, "") // the explicit limit applies, not TestMain's override
	ctx := context.Background()
	o, _, br := fixture(t)
	limit := 2.0
	o.Cfg.GateMaxLoad = &limit
	o.Cfg.GateLoadWait = config.Duration{Duration: time.Minute}
	var asked atomic.Int64
	o.Config = func() config.Config {
		c := o.Cfg
		if asked.Add(1) > 3 { // the gate's start and two polls see the limit
			zero := 0.0
			c.GateMaxLoad = &zero
		}
		return c
	}
	o.LoadProbe = sysload.NewFake(9.5, sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30}, 4)
	o.LoadPoll = time.Millisecond
	var buf bytes.Buffer
	o.Out = &buf
	tk, err := o.Store.GetTask(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	g, err := GateAtHead(ctx, o, tk, br, "publish")
	if err != nil || !g.Passed {
		t.Fatalf("gate = passed %v, %v\n%s", g.Passed, err, &buf)
	}
	if want := "t1: waiting for load (9.50 > gate_max_load 2)"; !strings.Contains(buf.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, &buf)
	}
}

// TestPublishLiveConfigLogsTheRealLoad: under a live config with gate_max_load = 0 the gate
// does not wait, and its command logs still record the machine's real load, not the idle
// reading the load wait uses.
func TestPublishLiveConfigLogsTheRealLoad(t *testing.T) {
	t.Setenv(config.MaxLoadEnv, "") // the explicit limit applies, not TestMain's override
	ctx := context.Background()
	o, _, br := fixture(t)
	o.Cfg.GateLoadWait = config.Duration{Duration: time.Minute}
	o.Config = func() config.Config {
		c := o.Cfg
		zero := 0.0
		c.GateMaxLoad = &zero
		return c
	}
	o.LoadProbe = sysload.NewFake(9.5, sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30}, 4)
	o.LoadPoll = time.Millisecond
	var buf bytes.Buffer
	o.Out = &buf
	tk, err := o.Store.GetTask(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	g, err := GateAtHead(ctx, o, tk, br, "publish")
	if err != nil || !g.Passed {
		t.Fatalf("gate = passed %v, %v\n%s", g.Passed, err, &buf)
	}
	if strings.Contains(buf.String(), "waiting for load") {
		t.Fatalf("gate_max_load = 0 waited:\n%s", &buf)
	}
	logs, _ := filepath.Glob(filepath.Join(o.Paths.Runs, "t1", "publish", "*.log"))
	if len(logs) == 0 {
		t.Fatal("no gate log written")
	}
	b, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	if want := gate.LoadLinePrefix + "load (1 min) 9.50 on 4 CPUs"; !strings.HasPrefix(string(b), want) {
		t.Fatalf("gate log does not start with %q:\n%s", want, b)
	}
}
