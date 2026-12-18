package gate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/sysload"
)

// loadWaitProbe counts the Load1 calls of a sysload.Fake and can run a hook on each.
type loadWaitProbe struct {
	*sysload.Fake
	mu     sync.Mutex
	calls  int
	onLoad func(call int)
}

func (p *loadWaitProbe) Load1() (float64, error) {
	p.mu.Lock()
	p.calls++
	n := p.calls
	p.mu.Unlock()
	if p.onLoad != nil {
		p.onLoad(n)
	}
	return p.Fake.Load1()
}

func (p *loadWaitProbe) loadCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// loadWaitClock returns a clock that moves step forward on every reading.
func loadWaitClock(step time.Duration) func() time.Time {
	var mu sync.Mutex
	t := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		t = t.Add(step)
		return t
	}
}

// loadWaitLog collects Logf lines.
type loadWaitLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *loadWaitLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *loadWaitLog) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// loadWaitMarker returns a command that creates a file, and the file.
func loadWaitMarker(t *testing.T) (cmd, path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "ran")
	return "touch " + path, path
}

func loadWaitRan(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestLoadWaitRunsCommandsOnceLoadDrops(t *testing.T) {
	t.Parallel()
	cmd, ran := loadWaitMarker(t)
	probe := &loadWaitProbe{Fake: &sysload.Fake{Loads: []float64{9, 8, 2}}}
	var waits []float64
	log := &loadWaitLog{}
	out, err := Check(context.Background(), Request{
		Options: checkCmd(t, cmd),
		Load: &LoadWait{
			Probe: probe, Max: 4, Wait: time.Hour, Poll: time.Millisecond,
			Now:    loadWaitClock(time.Second),
			OnWait: func(load float64) { waits = append(waits, load) },
			Logf:   log.logf,
		},
	})
	if err != nil || out.Interrupted {
		t.Fatalf("Check = %+v, %v; want a run", out, err)
	}
	if len(waits) != 1 || waits[0] != 9 {
		t.Errorf("OnWait calls = %v; want one with load 9", waits)
	}
	if n := probe.loadCalls(); n != 3 {
		t.Errorf("Load1 calls = %d; want 3", n)
	}
	if !out.Result.Passed || !loadWaitRan(ran) {
		t.Errorf("commands did not run and pass: %+v", out.Result)
	}
	if s := log.all(); s != "" {
		t.Errorf("Logf = %q; want nothing when the load dropped", s)
	}
}

func TestLoadWaitStartsAfterWaitWhenLoadStaysHigh(t *testing.T) {
	t.Parallel()
	cmd, ran := loadWaitMarker(t)
	probe := &loadWaitProbe{Fake: sysload.NewFake(12.5, sysload.Memory{}, 8)}
	log := &loadWaitLog{}
	waits := 0
	out, err := Check(context.Background(), Request{
		Options: checkCmd(t, cmd),
		Load: &LoadWait{
			Probe: probe, Max: 6, Wait: 5 * time.Second, Poll: time.Millisecond,
			Now:    loadWaitClock(time.Second),
			OnWait: func(float64) { waits++ },
			Logf:   log.logf,
		},
	})
	if err != nil || !out.Result.Passed || !loadWaitRan(ran) {
		t.Fatalf("Check = %+v, %v; want the commands to run after the wait", out, err)
	}
	if waits != 1 {
		t.Errorf("OnWait called %d times; want 1", waits)
	}
	s := log.all()
	for _, w := range []string{"12.50", "gate_max_load 6", "5s"} {
		if !strings.Contains(s, w) {
			t.Errorf("Logf = %q; lacks %q", s, w)
		}
	}
}

func TestLoadWaitMaxZeroNeverProbes(t *testing.T) {
	t.Parallel()
	cmd, ran := loadWaitMarker(t)
	probe := &loadWaitProbe{Fake: sysload.NewFake(100, sysload.Memory{}, 1)}
	out, err := Check(context.Background(), Request{
		Options: checkCmd(t, cmd),
		Load: &LoadWait{
			Probe: probe, Max: 0, Wait: time.Hour, Poll: time.Millisecond,
			Now:    loadWaitClock(time.Second),
			OnWait: func(float64) { t.Error("OnWait called with Max 0") },
		},
	})
	if err != nil || !out.Result.Passed || !loadWaitRan(ran) {
		t.Fatalf("Check = %+v, %v; want a run", out, err)
	}
	if n := probe.loadCalls(); n != 0 {
		t.Errorf("Load1 calls = %d; want 0", n)
	}
}

func TestLoadWaitLogsProbeErrorAndStarts(t *testing.T) {
	t.Parallel()
	cmd, ran := loadWaitMarker(t)
	probe := &loadWaitProbe{Fake: &sysload.Fake{LoadErr: errors.New("sysctl broke")}}
	log := &loadWaitLog{}
	out, err := Check(context.Background(), Request{
		Options: checkCmd(t, cmd),
		Load:    &LoadWait{Probe: probe, Max: 4, Wait: time.Hour, Poll: time.Millisecond, Now: loadWaitClock(time.Second), Logf: log.logf},
	})
	if err != nil || !out.Result.Passed || !loadWaitRan(ran) {
		t.Fatalf("Check = %+v, %v; want a run", out, err)
	}
	if s := log.all(); !strings.Contains(s, "sysctl broke") {
		t.Errorf("Logf = %q; want the probe error", s)
	}
}

func TestLoadWaitInterruptedReleasesSlotAndRunsNothing(t *testing.T) {
	t.Parallel()
	s := checkStore(t)
	cmd, ran := loadWaitMarker(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel on the third reading, while the gate waits inside its slot.
	probe := &loadWaitProbe{Fake: sysload.NewFake(50, sysload.Memory{}, 1), onLoad: func(n int) {
		if n == 3 {
			cancel()
		}
	}}
	acquired := false
	out, err := Check(ctx, Request{
		Options:    checkCmd(t, cmd),
		Slot:       checkSlot(s, "t1"),
		Load:       &LoadWait{Probe: probe, Max: 1, Wait: time.Hour, Poll: time.Millisecond, Now: loadWaitClock(time.Second)},
		OnAcquired: func() error { acquired = true; return nil },
	})
	if !out.Interrupted || !errors.Is(err, context.Canceled) {
		t.Fatalf("Check = %+v, %v; want Interrupted wrapping context.Canceled", out, err)
	}
	if acquired || loadWaitRan(ran) || len(out.Result.Commands) != 0 || !out.Started.IsZero() {
		t.Errorf("something ran: OnAcquired %v, command ran %v, result %+v", acquired, loadWaitRan(ran), out.Result)
	}
	if !checkSlotFree(t, s) {
		t.Error("the gate slot is still held after the interrupted wait")
	}
}

func TestLoadRecordWritesLoadAndSwapAtTopOfLogNotTail(t *testing.T) {
	t.Parallel()
	o := checkCmd(t, "echo hello")
	o.Probe = sysload.NewFake(3.25, sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30, SwapUsed: 2 << 30, SwapTotal: 4 << 30}, 8)
	g := Run(context.Background(), o)
	if !g.Passed {
		t.Fatalf("gate failed: %+v", g)
	}
	c := g.Commands[0]
	b, err := os.ReadFile(c.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	first, rest, _ := strings.Cut(string(b), "\n")
	for _, w := range []string{LoadLinePrefix, "3.25", "swap used 2.0 GiB", "RAM 16.0 GiB"} {
		if !strings.Contains(first, w) {
			t.Errorf("first log line %q lacks %q", first, w)
		}
	}
	if rest != "hello\n" {
		t.Errorf("log after the load line = %q; want the command's output", rest)
	}
	if c.Tail != "hello" {
		t.Errorf("Tail = %q; want only the command's output", c.Tail)
	}
}

func TestLoadRecordNamesProbeErrors(t *testing.T) {
	t.Parallel()
	o := checkCmd(t, "true")
	o.Probe = &sysload.Fake{LoadErr: errors.New("no loadavg"), MemErr: errors.New("no vm_stat")}
	g := Run(context.Background(), o)
	b, err := os.ReadFile(g.Commands[0].LogPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"no loadavg", "no vm_stat"} {
		if !strings.Contains(string(b), w) {
			t.Errorf("log %q lacks %q", b, w)
		}
	}
}
