package cli

import (
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/msidorkevich/mill/internal/awake"
)

// newRunAwake returns the sleep assertion of `mill run`, reporting to env.Stderr why it cannot
// be held. Inside a test binary with no env.AwakeStart it holds a process that does nothing,
// so no test starts caffeinate or depends on the machine having it.
func newRunAwake(env Env) *awake.Holder {
	o := awake.Options{Start: env.AwakeStart, Report: func(reason string) {
		fmt.Fprintf(env.Stderr, "mill run: %s\n", reason)
	}}
	if testing.Testing() {
		o.GOOS = "darwin"
		o.LookPath = func(string) (string, error) { return "/usr/bin/caffeinate", nil }
		if o.Start == nil {
			o.Start = func(string, ...string) (awake.Process, error) { return &idleProcess{}, nil }
		}
	}
	return awake.New(o)
}

// idleProcess is the caffeinate of a test binary that injects none: it does nothing.
type idleProcess struct{ stopped atomic.Bool }

func (p *idleProcess) Exited() bool { return p.stopped.Load() }

func (p *idleProcess) Stop() error {
	p.stopped.Store(true)
	return nil
}
