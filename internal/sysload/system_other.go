//go:build !darwin && !linux

package sysload

import (
	"fmt"
	"runtime"
)

// System returns the probe of this machine. Only darwin and linux are supported; elsewhere
// every reading fails with an error naming the platform.
func System() Probe { return otherProbe{} }

type otherProbe struct{}

func errUnsupported() error {
	return fmt.Errorf("reading load and memory is not supported on %s (only darwin and linux)", runtime.GOOS)
}

func (otherProbe) Load1() (float64, error) { return 0, errUnsupported() }

func (otherProbe) Memory() (Memory, error) { return Memory{}, errUnsupported() }

func (otherProbe) CPUs() int { return runtime.NumCPU() }
