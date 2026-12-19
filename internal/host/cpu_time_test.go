//go:build unix

package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// burnArgv is a child that does a bounded amount of CPU work and exits 0.
var burnArgv = []string{"/bin/sh", "-c", "i=0; while [ $i -lt 200000 ]; do i=$((i+1)); done; echo done"}

func TestCPUTimeExecHostReportsKnownNonZeroCPUOfWorkingChild(t *testing.T) {
	t.Parallel()
	h, err := NewExec().Start(context.Background(), ProcSpec{Argv: burnArgv, Env: []string{"PATH=/usr/bin:/bin"}, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ex, err := h.Wait()
	if err != nil {
		t.Fatal(err)
	}
	cpu, ok := ex.CPUTime()
	if ex.Code != 0 || !ok || cpu <= 0 {
		t.Fatalf("exit = %+v, CPUTime = %v, %v; want code 0 and known CPU > 0", ex, cpu, ok)
	}
}

func TestCPUTimeWrappedHostRecordsChildrenCPUNextToExitStatus(t *testing.T) {
	t.Parallel()
	cfg := wrapperConfig{poll: 10 * time.Millisecond, startTimeout: hangGuard, grace: hangGuard, pgrun: testenv.PgrunArgv()}
	dir := t.TempDir()
	h, err := startWrapped(context.Background(), &fakeTerminal{}, cfg, ProcSpec{
		Argv: burnArgv, Env: []string{"PATH=/usr/bin:/bin"}, Dir: t.TempDir(), StdoutPath: filepath.Join(dir, "out"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ex := waitHerdr(t, h)
	cpu, ok := ex.CPUTime()
	if ex.Code != 0 || !ok || cpu <= 0 {
		t.Fatalf("exit = %+v, CPUTime = %v, %v; want code 0 and known CPU > 0", ex, cpu, ok)
	}
	files := h.files
	if filepath.Dir(files.cpu) != filepath.Dir(files.exit) {
		t.Fatalf("cpu file %s is not next to exit file %s", files.cpu, files.exit)
	}
	b, err := os.ReadFile(files.cpu)
	if err != nil {
		t.Fatalf("the wrapper wrote no cpu file: %v", err)
	}
	if got, ok := parseTimes(string(b)); !ok || got != cpu {
		t.Fatalf("cpu file %q parses to %v, %v; want %v", b, got, ok, cpu)
	}
}

func TestCPUTimeMissingOrMalformedRecordIsUnknown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if cpu, ok := readCPUFile(filepath.Join(dir, "missing.cpu")); ok || cpu != 0 {
		t.Fatalf("missing file = %v, %v; want unknown", cpu, ok)
	}
	for _, s := range []string{
		"",
		"0m0.001s 0m0.002s\n",                       // no children line
		"0m0.001s 0m0.002s\n0m0.3s\n",               // one field
		"0m0.001s 0m0.002s\n0m0.3s 0m0.1\n",         // no unit
		"0m0.001s 0m0.002s\n0.3s 0.1s\n",            // no minutes
		"0m0.001s 0m0.002s\n0m-1.0s 0m0.1s\n",       // negative
		"0m0.001s 0m0.002s\nxm0.3s 0m0.1s\n",        // not a number
		"0m0.001s 0m0.002s\n0m0.3s 0m0.1s\nextra\n", // trailing line
	} {
		p := filepath.Join(dir, "bad.cpu")
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		if cpu, ok := readCPUFile(p); ok || cpu != 0 {
			t.Fatalf("record %q = %v, %v; want unknown", s, cpu, ok)
		}
	}
	if cpu, ok := (Exit{CPU: time.Second}).CPUTime(); ok || cpu != 0 {
		t.Fatalf("CPUTime of an unknown Exit = %v, %v; want unknown", cpu, ok)
	}
}

func TestCPUTimeParsesBashAndDashTimesOutput(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]time.Duration{
		"0m0.001s 0m0.002s\n0m0.313s 0m0.034s\n":             347 * time.Millisecond,
		"0m0.000000s 0m0.000000s\n0m0.140000s 0m0.040000s\n": 180 * time.Millisecond,
		"0m0.00s 0m0.00s\n1m2.50s 0m0.50s\n":                 63 * time.Second,
	} {
		got, ok := parseTimes(in)
		if !ok || (got-want).Abs() > time.Microsecond {
			t.Fatalf("parseTimes(%q) = %v, %v; want %v", strings.TrimSpace(in), got, ok, want)
		}
	}
}
