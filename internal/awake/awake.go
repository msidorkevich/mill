// Package awake keeps a macOS machine from idle sleep while work is in flight.
//
// A Holder counts the holders of a sleep assertion. The first Acquire starts
// `caffeinate -i -w <pid>`; the last Release stops it. Because of -w the
// assertion also ends when this process exits, whatever happens to the Holder.
package awake

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"sync"
)

// Process is a started caffeinate process.
type Process interface {
	// Exited reports whether the process has ended on its own or was stopped.
	Exited() bool
	// Stop ends the process and waits for it. Stopping a process that already
	// exited returns nil.
	Stop() error
}

// Starter starts the program at path with args.
type Starter func(path string, args ...string) (Process, error)

// Options configures a Holder. Zero fields take the real defaults.
type Options struct {
	// GOOS is the operating system; the assertion is held only on "darwin".
	// On any other value nothing is started and nothing is reported.
	GOOS string
	// LookPath finds caffeinate; defaults to exec.LookPath.
	LookPath func(string) (string, error)
	// Start starts caffeinate; defaults to running it with os/exec.
	Start Starter
	// PID is the process caffeinate waits on (-w); defaults to os.Getpid().
	PID int
	// Report receives why the assertion cannot be held on darwin: once when
	// caffeinate is not found, and on each failed start or stop. Nil discards
	// reports. It is never called on other systems.
	Report func(reason string)
}

// Holder holds the sleep assertion while at least one holder is outstanding.
// It is safe for concurrent use.
type Holder struct {
	opts Options

	mu       sync.Mutex
	count    int
	proc     Process
	path     string
	resolved bool // path lookup done
	reported bool // unavailability reported
	closed   bool
}

// New returns a Holder configured by opts.
func New(opts Options) *Holder {
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if opts.LookPath == nil {
		opts.LookPath = exec.LookPath
	}
	if opts.Start == nil {
		opts.Start = startExec
	}
	if opts.PID == 0 {
		opts.PID = os.Getpid()
	}
	return &Holder{opts: opts}
}

// Acquire adds a holder. It starts caffeinate when none is running, which is
// on the first holder or after caffeinate exited on its own. When caffeinate
// cannot be used, Acquire does nothing beyond reporting why on darwin; off
// darwin it does nothing and reports nothing. It never fails.
func (h *Holder) Acquire() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.count++
	if h.proc != nil && !h.proc.Exited() {
		return
	}
	h.proc = nil
	path, ok := h.available()
	if !ok {
		return
	}
	p, err := h.opts.Start(path, "-i", "-w", strconv.Itoa(h.opts.PID))
	if err != nil {
		h.report(fmt.Sprintf("starting %s failed: %v; the machine may sleep while work is in flight", path, err))
		return
	}
	h.proc = p
}

// Release removes a holder and stops caffeinate when it was the last one.
// A Release without a matching Acquire does nothing.
func (h *Holder) Release() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.count == 0 {
		return nil
	}
	h.count--
	if h.count > 0 {
		return nil
	}
	return h.stopLocked()
}

// Close stops caffeinate whatever the number of holders. Later Acquire and
// Release calls do nothing.
func (h *Holder) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	h.count = 0
	return h.stopLocked()
}

func (h *Holder) stopLocked() error {
	p := h.proc
	h.proc = nil
	if p == nil {
		return nil
	}
	if err := p.Stop(); err != nil {
		err = fmt.Errorf("stopping caffeinate failed: %w; end it with `pkill -x caffeinate` if the machine stays awake", err)
		h.report(err.Error())
		return err
	}
	return nil
}

// available resolves caffeinate once on darwin and reports once when it is not
// found. Other systems get no path and no report.
func (h *Holder) available() (string, bool) {
	if !h.resolved {
		h.resolved = true
		if h.opts.GOOS != "darwin" {
			return "", false
		}
		path, err := h.opts.LookPath("caffeinate")
		if err != nil {
			h.reportOnce(fmt.Sprintf("sleep assertion not held: caffeinate not found (%v); the machine may sleep while work is in flight", err))
			return "", false
		}
		h.path = path
	}
	return h.path, h.path != ""
}

func (h *Holder) reportOnce(reason string) {
	if h.reported {
		return
	}
	h.reported = true
	h.report(reason)
}

func (h *Holder) report(reason string) {
	if h.opts.Report != nil {
		h.opts.Report(reason)
	}
}

type execProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func startExec(path string, args ...string) (Process, error) {
	cmd := exec.Command(path, args...)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &execProcess{cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait() // a stopped caffeinate exits with a signal; Stop reports kill failures
		close(p.done)
	}()
	return p, nil
}

func (p *execProcess) Exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *execProcess) Stop() error {
	if err := p.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	<-p.done
	return nil
}
