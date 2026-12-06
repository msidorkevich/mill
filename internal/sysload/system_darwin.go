package sysload

import (
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

// System returns the probe of this machine: sysctl and vm_stat on darwin.
func System() Probe { return darwinProbe{} }

type darwinProbe struct{}

func run(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).Output()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return string(out), nil
}

func (darwinProbe) Load1() (float64, error) {
	out, err := run("sysctl", "-n", "vm.loadavg")
	if err != nil {
		return 0, err
	}
	return ParseDarwinLoadavg(out)
}

func (darwinProbe) Memory() (Memory, error) {
	out, err := run("sysctl", "-n", "hw.memsize")
	if err != nil {
		return Memory{}, err
	}
	total, err := ParseDarwinMemsize(out)
	if err != nil {
		return Memory{}, err
	}
	if out, err = run("sysctl", "-n", "vm.swapusage"); err != nil {
		return Memory{}, err
	}
	used, swapTotal, err := ParseDarwinSwapusage(out)
	if err != nil {
		return Memory{}, err
	}
	if out, err = run("vm_stat"); err != nil {
		return Memory{}, err
	}
	avail, err := ParseVMStat(out)
	if err != nil {
		return Memory{}, err
	}
	return Memory{TotalRAM: total, Available: avail, SwapUsed: used, SwapTotal: swapTotal}, nil
}

func (darwinProbe) CPUs() int { return runtime.NumCPU() }
