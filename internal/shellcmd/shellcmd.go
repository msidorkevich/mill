// Package shellcmd runs a command in its own process group and makes sure nothing it started
// outlives it: a timeout or a cancelled context kills the whole group, and so does the end of
// the command.
package shellcmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/msidorkevich/mill/internal/host"
)

// DefaultWaitDelay is the WaitDelay used when Spec.WaitDelay is zero.
const DefaultWaitDelay = 2 * time.Second

// defaultKillGroup kills a process group when Spec.KillGroup is nil; tests replace it to
// make the kill fail.
var defaultKillGroup = host.KillGroup

// Spec describes one command to run.
type Spec struct {
	// Argv is the program and its arguments; Shell builds one for a shell command.
	Argv []string
	// Dir is the working directory; empty means the current one.
	Dir string
	// Env is the environment; nil means the current process's.
	Env []string
	// Stdin is the command's input; nil means none.
	Stdin io.Reader
	// Stdout and Stderr receive the command's output; nil discards it. When they are
	// different writers they are written concurrently.
	Stdout, Stderr io.Writer
	// Timeout kills the group when it expires; zero or less means no timeout.
	Timeout time.Duration
	// After starts the timeout; the returned channel fires when it expires. Nil means
	// time.After. Tests inject it to time the command out at a moment they choose.
	After func(time.Duration) <-chan time.Time
	// WaitDelay bounds how long Wait waits for the output pipes after the process is gone
	// (held open, say, by a backgrounded child). Zero means DefaultWaitDelay.
	WaitDelay time.Duration
	// KillGroup kills a process group; nil means host.KillGroup. Callers' tests inject it to
	// make the kill fail.
	KillGroup func(pgid int) error
}

// Result describes how a command ended.
type Result struct {
	// ExitCode is the command's exit status; -1 when it did not start, was killed by a
	// signal, timed out or was cancelled.
	ExitCode int
	// TimedOut is set when the Spec timeout fired or ctx's deadline passed.
	TimedOut bool
	// Canceled is set when ctx was cancelled.
	Canceled bool
	// Err is why the command could not be started or waited for, or why its process group
	// could not be killed. It is nil when the command ran and its group is gone, whatever its
	// exit status.
	Err error
}

// LeftoverError is the part of Result.Err that says the processes the command left in its
// group could not be killed after it ended.
type LeftoverError struct {
	// Name is the command, its argv joined with spaces.
	Name string
	// Err is why the kill failed.
	Err error
}

func (e *LeftoverError) Error() string {
	return fmt.Sprintf("kill leftover processes of %s: %v", e.Name, e.Err)
}

func (e *LeftoverError) Unwrap() error { return e.Err }

// Shell returns the argv that runs command with sh -c.
func Shell(command string) []string {
	return []string{"sh", "-c", command}
}

// Run runs spec.Argv in its own process group. A timeout or a cancelled ctx kills the whole
// group, and once the command has ended its group is killed again, so backgrounded children
// never survive it.
func Run(ctx context.Context, spec Spec) Result {
	if len(spec.Argv) == 0 {
		return Result{ExitCode: -1, Err: errors.New("run command: no argv given: pass the program and its arguments")}
	}
	after := spec.After
	if after == nil {
		after = time.After
	}
	waitDelay := spec.WaitDelay
	if waitDelay == 0 {
		waitDelay = DefaultWaitDelay
	}
	name := strings.Join(spec.Argv, " ")
	killGroup := spec.KillGroup
	if killGroup == nil {
		killGroup = defaultKillGroup
	}

	// tctx ends with cause DeadlineExceeded when the timeout fires or ctx's own deadline passes.
	tctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if spec.Timeout > 0 {
		expired := after(spec.Timeout)
		go func() {
			select {
			case <-expired:
				cancel(context.DeadlineExceeded)
			case <-tctx.Done():
			}
		}()
	}

	cmd := exec.CommandContext(tctx, spec.Argv[0], spec.Argv[1:]...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	cmd.Stdin = spec.Stdin
	cmd.Stdout = spec.Stdout
	cmd.Stderr = spec.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Wait synchronises with the goroutine that calls Cancel, so cancelErr is safe to read
	// after Wait returns.
	var cancelErr error
	cmd.Cancel = func() error {
		cancelErr = killGroup(cmd.Process.Pid)
		return cancelErr
	}
	cmd.WaitDelay = waitDelay

	if err := cmd.Start(); err != nil {
		res := ended(ctx, tctx, Result{ExitCode: -1})
		// A context that ended before Start is reported as TimedOut or Canceled; any other
		// start failure is an error.
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			res.Err = fmt.Errorf("start %s: %w: check that the program exists and the directory %q is usable", name, err, spec.Dir)
		}
		return res
	}
	waitErr := cmd.Wait()
	// Kill anything the command left running in its group (e.g. backgrounded children).
	killErr := killGroup(cmd.Process.Pid)

	res := Result{}
	var ee *exec.ExitError
	var errs []error
	switch {
	case waitErr == nil:
	case errors.As(waitErr, &ee):
		res.ExitCode = ee.ExitCode()
	default:
		res.ExitCode = -1
		if tctx.Err() == nil || !errors.Is(waitErr, tctx.Err()) {
			errs = append(errs, fmt.Errorf("wait for %s: %w", name, waitErr))
		}
	}
	if cancelErr != nil && !errors.Is(cancelErr, os.ErrProcessDone) {
		errs = append(errs, fmt.Errorf("kill process group of %s on timeout or cancel: %w", name, cancelErr))
	}
	if killErr != nil {
		errs = append(errs, &LeftoverError{Name: name, Err: killErr})
	}
	res.Err = errors.Join(errs...)
	res = ended(ctx, tctx, res)
	if res.Err != nil && res.ExitCode == 0 {
		res.ExitCode = -1
	}
	return res
}

// ended sets TimedOut or Canceled in res when tctx ended because of the timeout, ctx's
// deadline or ctx's cancellation; such a run has exit code -1.
func ended(ctx, tctx context.Context, res Result) Result {
	switch {
	case errors.Is(context.Cause(tctx), context.DeadlineExceeded):
		res.TimedOut = true
	case errors.Is(ctx.Err(), context.Canceled):
		res.Canceled = true
	default:
		return res
	}
	res.ExitCode = -1
	return res
}
