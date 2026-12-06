package sysload

import "sync"

// Fake is a Probe with fixed or sequenced readings for tests. Each call to Load1 or Memory
// returns the next value of its sequence and keeps returning the last one once the sequence
// is used up. A non-nil LoadErr or MemErr is returned instead of a value. Safe for
// concurrent use.
type Fake struct {
	Loads    []float64
	Memories []Memory
	LoadErr  error
	MemErr   error
	NumCPU   int // CPUs; 0 means 1

	mu        sync.Mutex
	loadCalls int
	memCalls  int
}

// NewFake returns a Fake that always reports load and m.
func NewFake(load float64, m Memory, cpus int) *Fake {
	return &Fake{Loads: []float64{load}, Memories: []Memory{m}, NumCPU: cpus}
}

// Load1 returns the next load of the sequence, or LoadErr.
func (f *Fake) Load1() (float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.LoadErr != nil {
		return 0, f.LoadErr
	}
	if len(f.Loads) == 0 {
		return 0, nil
	}
	v := f.Loads[min(f.loadCalls, len(f.Loads)-1)]
	f.loadCalls++
	return v, nil
}

// Memory returns the next memory state of the sequence, or MemErr.
func (f *Fake) Memory() (Memory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.MemErr != nil {
		return Memory{}, f.MemErr
	}
	if len(f.Memories) == 0 {
		return Memory{}, nil
	}
	v := f.Memories[min(f.memCalls, len(f.Memories)-1)]
	f.memCalls++
	return v, nil
}

// CPUs returns NumCPU, or 1 when it is unset.
func (f *Fake) CPUs() int {
	if f.NumCPU <= 0 {
		return 1
	}
	return f.NumCPU
}
