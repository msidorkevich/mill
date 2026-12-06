package doctor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/sysload"
)

// calmMemory is a probe reporting a machine with plenty of free RAM and no swap, so tests
// never read the real machine's memory.
func calmMemory() *sysload.Fake {
	return sysload.NewFake(0.5, sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30, SwapTotal: 2 << 30}, 8)
}

func memoryCheck(t *testing.T, p sysload.Probe) Check {
	t.Helper()
	dir := gitRepo(t)
	initRepo(t, dir, `check_cmd = "go test ./..."`)
	o := fakeEnv{tools: goodTools}.opts(dir)
	o.Memory = p
	r := Run(context.Background(), o)
	c, ok := byName(r)["memory"]
	if !ok {
		t.Fatalf("no memory check in %+v", r.Checks)
	}
	return c
}

func TestMemoryCheckOKWhenCalm(t *testing.T) {
	t.Parallel()
	c := memoryCheck(t, calmMemory())
	if c.Status != OK || !strings.Contains(c.Detail, "16.0 GiB RAM") {
		t.Errorf("memory = %+v; want ok naming the RAM", c)
	}
}

func TestMemoryCheckWarnsOnHeavySwap(t *testing.T) {
	t.Parallel()
	heavy := sysload.NewFake(30, sysload.Memory{TotalRAM: 16 << 30, Available: 2 << 30, SwapUsed: 21 << 30, SwapTotal: 22 << 30}, 12)
	c := memoryCheck(t, heavy)
	if c.Status != Warn {
		t.Fatalf("memory status = %s; want warn (%s)", c.Status, c.Detail)
	}
	for _, want := range []string{"swap used 21.0 GiB", "16.0 GiB RAM", `gate_env = ["GOFLAGS=-p=3"]`, "agent_env", ".mill/config.toml"} {
		if !strings.Contains(c.Detail, want) {
			t.Errorf("memory detail %q lacks %q", c.Detail, want)
		}
	}
}

func TestMemoryCheckWarnsOnLowAvailableMemory(t *testing.T) {
	t.Parallel()
	low := sysload.NewFake(1, sysload.Memory{TotalRAM: 16 << 30, Available: 300 << 20}, 4)
	c := memoryCheck(t, low)
	if c.Status != Warn || !strings.Contains(c.Detail, "300 MiB available") || !strings.Contains(c.Detail, "GOFLAGS=-p=1") {
		t.Errorf("memory = %+v; want warn naming 300 MiB available and GOFLAGS=-p=1", c)
	}
}

func TestMemoryProbeErrorWarnsNeverOK(t *testing.T) {
	t.Parallel()
	c := memoryCheck(t, &sysload.Fake{MemErr: errors.New("vm_stat: exit status 1")})
	if c.Status != Warn || !strings.Contains(c.Detail, "vm_stat: exit status 1") {
		t.Errorf("memory = %+v; want warn carrying the probe error", c)
	}
}

func TestMemoryCheckRunsWithoutARepository(t *testing.T) {
	t.Parallel()
	o := fakeEnv{}.opts(t.TempDir())
	o.Memory = &sysload.Fake{MemErr: errors.New("unsupported")}
	if c := byName(Run(context.Background(), o))["memory"]; c.Status != Warn {
		t.Errorf("memory = %+v; want warn even when git is missing", c)
	}
}
