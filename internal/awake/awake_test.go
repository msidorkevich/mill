package awake

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
)

type fakeProc struct {
	mu      sync.Mutex
	exited  bool
	stopped int
}

func (p *fakeProc) Exited() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exited
}

func (p *fakeProc) Stop() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped++
	p.exited = true
	return nil
}

func (p *fakeProc) exit() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.exited = true
}

type fakeStarter struct {
	mu    sync.Mutex
	procs []*fakeProc
	calls [][]string
}

func (s *fakeStarter) start(path string, args ...string) (Process, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := &fakeProc{}
	s.procs = append(s.procs, p)
	s.calls = append(s.calls, append([]string{path}, args...))
	return p, nil
}

// running counts started processes that were neither stopped nor exited.
func (s *fakeStarter) running() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, p := range s.procs {
		if !p.Exited() {
			n++
		}
	}
	return n
}

func (s *fakeStarter) started() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.procs)
}

func newHolder(s *fakeStarter, report func(string)) *Holder {
	return New(Options{
		GOOS:     "darwin",
		LookPath: func(string) (string, error) { return "/usr/bin/caffeinate", nil },
		Start:    s.start,
		PID:      4242,
		Report:   report,
	})
}

func TestHolderFirstAcquireStartsOneCaffeinate(t *testing.T) {
	s := &fakeStarter{}
	h := newHolder(s, nil)
	h.Acquire()
	h.Acquire()
	h.Acquire()
	if s.started() != 1 {
		t.Fatalf("started %d processes, want 1", s.started())
	}
	want := []string{"/usr/bin/caffeinate", "-i", "-w", "4242"}
	if !reflect.DeepEqual(s.calls[0], want) {
		t.Fatalf("started %q, want %q", s.calls[0], want)
	}
}

func TestHolderLastReleaseStops(t *testing.T) {
	s := &fakeStarter{}
	h := newHolder(s, nil)
	h.Acquire()
	h.Acquire()
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	if s.running() != 1 {
		t.Fatalf("running %d after first release, want 1", s.running())
	}
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	if s.running() != 0 || s.procs[0].stopped != 1 {
		t.Fatalf("running %d, stopped %d after last release; want 0 running, 1 stop", s.running(), s.procs[0].stopped)
	}
	// An unmatched Release does nothing.
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	if s.procs[0].stopped != 1 {
		t.Fatalf("stopped %d times, want 1", s.procs[0].stopped)
	}
}

func TestHolderCloseStopsWithHoldersOutstanding(t *testing.T) {
	s := &fakeStarter{}
	h := newHolder(s, nil)
	h.Acquire()
	h.Acquire()
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if s.running() != 0 || s.procs[0].stopped != 1 {
		t.Fatalf("running %d, stopped %d after Close; want 0 running, 1 stop", s.running(), s.procs[0].stopped)
	}
	h.Acquire()
	if s.started() != 1 {
		t.Fatalf("Acquire after Close started a process")
	}
}

func TestHolderConcurrentAcquireReleaseLeavesNothingRunning(t *testing.T) {
	s := &fakeStarter{}
	h := newHolder(s, nil)
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				h.Acquire()
				if err := h.Release(); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if s.started() == 0 {
		t.Fatal("no process was started")
	}
	if s.running() != 0 {
		t.Fatalf("%d processes running after all releases, want 0", s.running())
	}
}

func TestHolderMissingCaffeinateOnDarwinReportsOnce(t *testing.T) {
	s := &fakeStarter{}
	var reports []string
	h := New(Options{
		GOOS:     "darwin",
		LookPath: func(string) (string, error) { return "", errors.New("not in PATH") },
		Start:    s.start,
		PID:      4242,
		Report:   func(r string) { reports = append(reports, r) },
	})
	h.Acquire()
	h.Acquire()
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	h.Acquire()
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if s.started() != 0 {
		t.Fatalf("started %d processes, want 0", s.started())
	}
	if len(reports) != 1 || !strings.Contains(reports[0], "caffeinate not found") {
		t.Fatalf("reports %q, want one saying caffeinate not found", reports)
	}
}

func TestHolderOnLinuxStartsNothingAndReportsNothing(t *testing.T) {
	s := &fakeStarter{}
	var reports []string
	h := New(Options{
		GOOS:     "linux",
		LookPath: func(string) (string, error) { return "/usr/bin/caffeinate", nil },
		Start:    s.start,
		PID:      4242,
		Report:   func(r string) { reports = append(reports, r) },
	})
	h.Acquire()
	h.Acquire()
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	if err := h.Release(); err != nil {
		t.Fatal(err)
	}
	h.Acquire()
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if s.started() != 0 {
		t.Fatalf("started %d processes, want 0", s.started())
	}
	if len(reports) != 0 {
		t.Fatalf("reports %q, want none", reports)
	}
}

func TestHolderRestartsExitedProcessAtNextAcquire(t *testing.T) {
	s := &fakeStarter{}
	h := newHolder(s, nil)
	h.Acquire()
	s.procs[0].exit()
	h.Acquire()
	if s.started() != 2 {
		t.Fatalf("started %d processes, want 2", s.started())
	}
	if s.running() != 1 {
		t.Fatalf("running %d, want 1", s.running())
	}
	for i := 0; i < 2; i++ {
		if err := h.Release(); err != nil {
			t.Fatal(err)
		}
	}
	if s.running() != 0 || s.procs[1].stopped != 1 {
		t.Fatalf("restarted process not stopped by the last release")
	}
}
