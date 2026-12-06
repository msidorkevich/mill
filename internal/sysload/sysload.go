// Package sysload reads the machine's load average and memory state: how busy the CPUs are
// and whether parallel work has pushed the machine into heavy swapping. The parsers are pure
// functions over the text of the commands and files the real probe reads, so tests feed them
// fixtures; other packages' tests use Fake.
package sysload

import (
	"bufio"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Probe reads the machine's load and memory.
type Probe interface {
	// Load1 is the one-minute load average.
	Load1() (float64, error)
	// Memory is the current RAM and swap state.
	Memory() (Memory, error)
	// CPUs is the number of logical CPUs.
	CPUs() int
}

// Memory is the RAM and swap state, all in bytes.
type Memory struct {
	TotalRAM  uint64 // physical memory
	Available uint64 // memory free for new work without swapping (free + reclaimable)
	SwapUsed  uint64
	SwapTotal uint64
}

const (
	kib = 1 << 10
	mib = 1 << 20
	gib = 1 << 30
)

// Pressure reports whether m shows heavy memory pressure: swap used beyond half the RAM, or
// less than 5% of the RAM available. The reason names the numbers either way.
func Pressure(m Memory) (heavy bool, reason string) {
	switch {
	case m.SwapUsed > m.TotalRAM/2:
		return true, fmt.Sprintf("swap used %s is more than half of %s RAM (%s available)",
			FormatBytes(m.SwapUsed), FormatBytes(m.TotalRAM), FormatBytes(m.Available))
	case m.Available < m.TotalRAM/20:
		return true, fmt.Sprintf("%s available is under 5%% of %s RAM (swap used %s)",
			FormatBytes(m.Available), FormatBytes(m.TotalRAM), FormatBytes(m.SwapUsed))
	}
	return false, fmt.Sprintf("%s of %s RAM available, swap used %s of %s",
		FormatBytes(m.Available), FormatBytes(m.TotalRAM), FormatBytes(m.SwapUsed), FormatBytes(m.SwapTotal))
}

// FormatBytes renders n as GiB with one decimal from 1 GiB up, as whole MiB below.
func FormatBytes(n uint64) string {
	if n >= gib {
		return fmt.Sprintf("%.1f GiB", float64(n)/gib)
	}
	return fmt.Sprintf("%d MiB", n/mib)
}

// ParseDarwinLoadavg parses `sysctl -n vm.loadavg`, e.g. "{ 4.71 6.19 12.20 }", into the
// one-minute load average.
func ParseDarwinLoadavg(s string) (float64, error) {
	f := strings.Fields(strings.NewReplacer("{", " ", "}", " ").Replace(s))
	if len(f) == 0 {
		return 0, fmt.Errorf("parse vm.loadavg %q: no values", strings.TrimSpace(s))
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return 0, fmt.Errorf("parse vm.loadavg %q: %w", strings.TrimSpace(s), err)
	}
	return v, nil
}

// ParseDarwinMemsize parses `sysctl -n hw.memsize`: the RAM in bytes.
func ParseDarwinMemsize(s string) (uint64, error) {
	v, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse hw.memsize %q: %w", strings.TrimSpace(s), err)
	}
	if v == 0 {
		return 0, errors.New("parse hw.memsize: RAM size is 0")
	}
	return v, nil
}

// ParseDarwinSwapusage parses `sysctl -n vm.swapusage`, e.g.
// "total = 2048.00M  used = 1024.00M  free = 1024.00M  (encrypted)", into used and total bytes.
func ParseDarwinSwapusage(s string) (used, total uint64, err error) {
	f := strings.Fields(s)
	var haveUsed, haveTotal bool
	for i := 0; i+2 < len(f); i++ {
		if f[i+1] != "=" || (f[i] != "used" && f[i] != "total") {
			continue
		}
		v, perr := parseSize(f[i+2])
		if perr != nil {
			return 0, 0, fmt.Errorf("parse vm.swapusage %q: %w", strings.TrimSpace(s), perr)
		}
		if f[i] == "used" {
			used, haveUsed = v, true
		} else {
			total, haveTotal = v, true
		}
	}
	if !haveUsed || !haveTotal {
		return 0, 0, fmt.Errorf("parse vm.swapusage %q: want total = and used = fields", strings.TrimSpace(s))
	}
	return used, total, nil
}

// parseSize parses a sysctl size such as "1024.00M": a number with an optional K, M, G or T
// suffix (powers of 1024).
func parseSize(s string) (uint64, error) {
	mult := 1.0
	if n := len(s); n > 0 {
		switch s[n-1] {
		case 'K', 'k':
			mult = kib
		case 'M', 'm':
			mult = mib
		case 'G', 'g':
			mult = gib
		case 'T', 't':
			mult = gib * kib
		}
		if mult != 1 {
			s = s[:n-1]
		}
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("bad size %q", s)
	}
	return uint64(v * mult), nil
}

// ParseVMStat parses darwin `vm_stat` output into the bytes available for new work: free,
// inactive and speculative pages times the page size it reports.
func ParseVMStat(s string) (uint64, error) {
	var pageSize uint64
	pages := map[string]uint64{}
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		line := sc.Text()
		if i := strings.Index(line, "page size of "); i >= 0 {
			f := strings.Fields(line[i+len("page size of "):])
			if len(f) == 0 {
				return 0, fmt.Errorf("parse vm_stat: no page size in %q", line)
			}
			v, err := strconv.ParseUint(f[0], 10, 64)
			if err != nil {
				return 0, fmt.Errorf("parse vm_stat page size in %q: %w", line, err)
			}
			pageSize = v
			continue
		}
		name, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		switch name {
		case "Pages free", "Pages inactive", "Pages speculative":
			v, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(val), "."), 10, 64)
			if err != nil {
				return 0, fmt.Errorf("parse vm_stat %q: %w", line, err)
			}
			pages[name] = v
		}
	}
	if pageSize == 0 {
		return 0, errors.New("parse vm_stat: no page size line")
	}
	if _, ok := pages["Pages free"]; !ok {
		return 0, errors.New("parse vm_stat: no \"Pages free\" line")
	}
	if _, ok := pages["Pages inactive"]; !ok {
		return 0, errors.New("parse vm_stat: no \"Pages inactive\" line")
	}
	return (pages["Pages free"] + pages["Pages inactive"] + pages["Pages speculative"]) * pageSize, nil
}

// ParseProcLoadavg parses linux /proc/loadavg, e.g. "0.52 0.58 0.59 1/389 12345", into the
// one-minute load average.
func ParseProcLoadavg(s string) (float64, error) {
	f := strings.Fields(s)
	if len(f) == 0 {
		return 0, errors.New("parse /proc/loadavg: empty")
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return 0, fmt.Errorf("parse /proc/loadavg %q: %w", strings.TrimSpace(s), err)
	}
	return v, nil
}

// ParseProcMeminfo parses linux /proc/meminfo: MemTotal, MemAvailable, SwapTotal and
// SwapFree, given in kB.
func ParseProcMeminfo(s string) (Memory, error) {
	want := []string{"MemTotal", "MemAvailable", "SwapTotal", "SwapFree"}
	vals := map[string]uint64{}
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		name, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		known := false
		for _, w := range want {
			known = known || w == name
		}
		if !known || len(f) == 0 {
			continue
		}
		v, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			return Memory{}, fmt.Errorf("parse /proc/meminfo %s: %w", name, err)
		}
		if len(f) > 1 && f[1] == "kB" {
			v *= kib
		}
		vals[name] = v
	}
	for _, w := range want {
		if _, ok := vals[w]; !ok {
			return Memory{}, fmt.Errorf("parse /proc/meminfo: no %s line", w)
		}
	}
	m := Memory{TotalRAM: vals["MemTotal"], Available: vals["MemAvailable"], SwapTotal: vals["SwapTotal"]}
	if vals["SwapFree"] < m.SwapTotal {
		m.SwapUsed = m.SwapTotal - vals["SwapFree"]
	}
	return m, nil
}
