package sysload

import (
	"errors"
	"strings"
	"testing"
)

const vmStatFixture = `Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:                                     3734.
Pages active:                                 185531.
Pages inactive:                               184067.
Pages speculative:                               531.
Pages throttled:                                   0.
Pages wired down:                             231988.
Swapins:                                    12345678.
`

const meminfoFixture = `MemTotal:       16303428 kB
MemFree:          512000 kB
MemAvailable:    8151714 kB
Buffers:          123456 kB
SwapCached:            0 kB
SwapTotal:       2097148 kB
SwapFree:        1048574 kB
HugePages_Total:       0
`

func TestDarwinParsersReadSysctlAndVMStat(t *testing.T) {
	t.Parallel()
	load, err := ParseDarwinLoadavg("{ 4.71 6.19 12.20 }\n")
	if err != nil || load != 4.71 {
		t.Errorf("ParseDarwinLoadavg = %v, %v; want 4.71", load, err)
	}
	total, err := ParseDarwinMemsize("17179869184\n")
	if err != nil || total != 16*gib {
		t.Errorf("ParseDarwinMemsize = %d, %v; want %d", total, err, uint64(16*gib))
	}
	avail, err := ParseVMStat(vmStatFixture)
	if want := uint64(3734+184067+531) * 16384; err != nil || avail != want {
		t.Errorf("ParseVMStat = %d, %v; want %d", avail, err, want)
	}

	swaps := []struct {
		in          string
		used, total uint64
	}{
		{"total = 2048.00M  used = 1024.50M  free = 1023.50M  (encrypted)\n", uint64(1024.5 * mib), 2048 * mib},
		{"total = 0.00M  used = 0.00M  free = 0.00M  (encrypted)", 0, 0},
		{"total = 22.00G  used = 21.25G  free = 0.75G", uint64(21.25 * gib), 22 * gib},
	}
	for _, tc := range swaps {
		used, total, err := ParseDarwinSwapusage(tc.in)
		if err != nil || used != tc.used || total != tc.total {
			t.Errorf("ParseDarwinSwapusage(%q) = %d, %d, %v; want %d, %d", tc.in, used, total, err, tc.used, tc.total)
		}
	}
}

func TestDarwinParsersRejectGarbage(t *testing.T) {
	t.Parallel()
	if _, err := ParseDarwinLoadavg("{ }"); err == nil {
		t.Error("ParseDarwinLoadavg accepted empty braces")
	}
	if _, err := ParseDarwinMemsize("lots"); err == nil {
		t.Error("ParseDarwinMemsize accepted text")
	}
	if _, _, err := ParseDarwinSwapusage("total = 2048.00M"); err == nil {
		t.Error("ParseDarwinSwapusage accepted a line without used")
	}
	if _, _, err := ParseDarwinSwapusage("total = xM used = 1M"); err == nil {
		t.Error("ParseDarwinSwapusage accepted a bad size")
	}
	if _, err := ParseVMStat("Pages free: 1.\nPages inactive: 2.\n"); err == nil {
		t.Error("ParseVMStat accepted output without a page size")
	}
	if _, err := ParseVMStat("(page size of 4096 bytes)\nPages inactive: 2.\n"); err == nil {
		t.Error("ParseVMStat accepted output without free pages")
	}
}

func TestLinuxParsersReadProcFiles(t *testing.T) {
	t.Parallel()
	load, err := ParseProcLoadavg("0.52 0.58 0.59 1/389 12345\n")
	if err != nil || load != 0.52 {
		t.Errorf("ParseProcLoadavg = %v, %v; want 0.52", load, err)
	}
	m, err := ParseProcMeminfo(meminfoFixture)
	want := Memory{TotalRAM: 16303428 * kib, Available: 8151714 * kib, SwapUsed: (2097148 - 1048574) * kib, SwapTotal: 2097148 * kib}
	if err != nil || m != want {
		t.Errorf("ParseProcMeminfo = %+v, %v; want %+v", m, err, want)
	}
}

func TestLinuxParsersRejectGarbage(t *testing.T) {
	t.Parallel()
	if _, err := ParseProcLoadavg(""); err == nil {
		t.Error("ParseProcLoadavg accepted empty text")
	}
	if _, err := ParseProcMeminfo("MemTotal: 100 kB\nSwapTotal: 0 kB\nSwapFree: 0 kB\n"); err == nil || !strings.Contains(err.Error(), "MemAvailable") {
		t.Errorf("ParseProcMeminfo without MemAvailable: err = %v; want one naming MemAvailable", err)
	}
	if _, err := ParseProcMeminfo("MemTotal: x kB\n"); err == nil {
		t.Error("ParseProcMeminfo accepted a bad number")
	}
}

func TestPressureFlagsHeavySwapAndLowAvailable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		m     Memory
		heavy bool
		want  []string
	}{
		{"calm", Memory{TotalRAM: 16 * gib, Available: 8 * gib, SwapUsed: 1 * gib, SwapTotal: 2 * gib}, false, []string{"8.0 GiB", "16.0 GiB"}},
		{"swap exactly half", Memory{TotalRAM: 16 * gib, Available: 4 * gib, SwapUsed: 8 * gib, SwapTotal: 10 * gib}, false, nil},
		{"swap over half", Memory{TotalRAM: 16 * gib, Available: 4 * gib, SwapUsed: 9 * gib, SwapTotal: 10 * gib}, true, []string{"swap used 9.0 GiB", "16.0 GiB RAM"}},
		{"available under 5%", Memory{TotalRAM: 16 * gib, Available: 512 * mib, SwapUsed: 0, SwapTotal: 0}, true, []string{"512 MiB available", "16.0 GiB RAM"}},
		{"available at 5%", Memory{TotalRAM: 20 * gib, Available: 1 * gib}, false, nil},
	}
	for _, tc := range tests {
		heavy, reason := Pressure(tc.m)
		if heavy != tc.heavy {
			t.Errorf("%s: heavy = %v; want %v (%s)", tc.name, heavy, tc.heavy, reason)
		}
		for _, w := range tc.want {
			if !strings.Contains(reason, w) {
				t.Errorf("%s: reason %q lacks %q", tc.name, reason, w)
			}
		}
	}
}

func TestFakeReturnsSequenceThenRepeatsLast(t *testing.T) {
	t.Parallel()
	a, b := Memory{TotalRAM: 1}, Memory{TotalRAM: 2}
	f := &Fake{Loads: []float64{1, 2}, Memories: []Memory{a, b}, NumCPU: 8}
	for i, want := range []float64{1, 2, 2} {
		if got, err := f.Load1(); err != nil || got != want {
			t.Errorf("Load1 call %d = %v, %v; want %v", i, got, err, want)
		}
	}
	for i, want := range []Memory{a, b, b} {
		if got, err := f.Memory(); err != nil || got != want {
			t.Errorf("Memory call %d = %+v, %v; want %+v", i, got, err, want)
		}
	}
	if f.CPUs() != 8 {
		t.Errorf("CPUs = %d; want 8", f.CPUs())
	}
	boom := errors.New("boom")
	f = &Fake{MemErr: boom, LoadErr: boom}
	if _, err := f.Memory(); !errors.Is(err, boom) {
		t.Errorf("Memory err = %v; want boom", err)
	}
	if _, err := f.Load1(); !errors.Is(err, boom) {
		t.Errorf("Load1 err = %v; want boom", err)
	}
}
