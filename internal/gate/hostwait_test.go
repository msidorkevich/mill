package gate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/testenv"
)

// hostWaitEndless returns a command that creates the file started and then runs until it is
// killed. It never ends by itself while the test runs; a shell left behind ends once the
// test's temporary directory is removed.
func hostWaitEndless(t *testing.T) (cmd, started string) {
	t.Helper()
	dir := t.TempDir()
	started = filepath.Join(dir, "started")
	return ": > " + testenv.Quote(started) + "; " + testenv.WaitForFileUntilGoneScript(dir, "never"), started
}

func hostWaitExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// hostWaitCancel calls cancel, in the background, once the file at path exists. If it never
// appears the test fails, and cancel is called so that the test ends.
func hostWaitCancel(t *testing.T, path string, cancel context.CancelFunc) {
	t.Helper()
	done := make(chan struct{})
	t.Cleanup(func() { <-done }) // runs after ctx is cancelled: cleanups run last to first
	ctx := testenv.HangContext(t)
	go func() {
		defer close(done)
		defer cancel()
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for !hostWaitExists(path) {
			select {
			case <-tick.C:
			case <-ctx.Done():
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					t.Errorf("%s did not appear", path)
				}
				return
			}
		}
	}()
}

// hostWaitStarted is the exec host, except that the end of the gate's context reaches a
// command only once the command has created the file started. A test of the gate's timeout
// uses it so that the timeout, however short, never hits a command that is still starting.
type hostWaitStarted struct {
	host.Host
	t       *testing.T
	started string
}

func newHostWaitStarted(t *testing.T, started string) host.Host {
	return &hostWaitStarted{Host: host.NewExec(), t: t, started: started}
}

// Start implements host.Host. The gate calls it on the goroutine of Run, the test's own.
func (h *hostWaitStarted) Start(ctx context.Context, spec host.ProcSpec) (host.Handle, error) {
	cmdCtx, kill := context.WithCancel(context.WithoutCancel(ctx))
	h.t.Cleanup(kill)
	hd, err := h.Host.Start(cmdCtx, spec)
	if err != nil {
		return nil, err
	}
	testenv.Eventually(h.t, "the gate command to create "+h.started, func() bool { return hostWaitExists(h.started) })
	context.AfterFunc(ctx, kill)
	return hd, nil
}
