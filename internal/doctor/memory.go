package doctor

import (
	"fmt"

	"github.com/msidorkevich/mill/internal/sysload"
)

// checkMemory warns when the machine is under heavy memory pressure, which parallel gates
// and agents' test runs cause by each starting as many test binaries as there are CPUs. A
// probe that cannot read the memory state warns too: the check never passes undecided.
func checkMemory(p sysload.Probe) Check {
	c := Check{Name: "memory", Status: Warn}
	m, err := p.Memory()
	if err != nil {
		c.Detail = fmt.Sprintf("could not read memory pressure: %v; check memory and swap by hand before running many tasks in parallel", err)
		return c
	}
	heavy, reason := sysload.Pressure(m)
	if !heavy {
		c.Status, c.Detail = OK, reason
		return c
	}
	n := max(1, p.CPUs()/4)
	c.Detail = fmt.Sprintf("heavy memory pressure: %s; parallel test runs are likely swapping: limit test parallelism in .mill/config.toml, e.g. gate_env = [\"GOFLAGS=-p=%d\"] and agent_env = [\"GOFLAGS=-p=%d\"], or run fewer tasks at once", reason, n, n)
	return c
}
