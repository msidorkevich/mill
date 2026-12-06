package sysload

import (
	"fmt"
	"os"
	"runtime"
)

// System returns the probe of this machine: /proc/loadavg and /proc/meminfo on linux.
func System() Probe { return linuxProbe{} }

type linuxProbe struct{}

func readFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	return string(b), nil
}

func (linuxProbe) Load1() (float64, error) {
	s, err := readFile("/proc/loadavg")
	if err != nil {
		return 0, err
	}
	return ParseProcLoadavg(s)
}

func (linuxProbe) Memory() (Memory, error) {
	s, err := readFile("/proc/meminfo")
	if err != nil {
		return Memory{}, err
	}
	return ParseProcMeminfo(s)
}

func (linuxProbe) CPUs() int { return runtime.NumCPU() }
