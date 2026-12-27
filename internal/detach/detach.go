// Package detach starts a mill command that outlives the process that started it.
package detach

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/store"
)

// Start starts exe with args in dir in its own session, so that it has no controlling terminal
// and neither the starter's quit nor a terminal hangup reaches it. Its stdin is /dev/null and
// its stdout and stderr are appended to logPath, whose directory is created when missing. The
// command gets store.OpOriginEnv set to origin. Start releases the process without waiting for
// it and returns its pid.
func Start(exe, dir string, args []string, logPath, origin string) (int, error) {
	cmd, err := start(exe, dir, args, logPath, origin)
	if err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	if err := cmd.Process.Release(); err != nil {
		return pid, fmt.Errorf("release mill %v (pid %d): %w", args, pid, err)
	}
	return pid, nil
}

// Exit is how a command started by StartWaited ended. Code is its exit code, -1 when a signal
// ended it. Err is set only when waiting for the command failed.
type Exit struct {
	Code int
	Err  error
}

// StartWaited starts exe as Start does but keeps the process: a goroutine waits for it, which
// reaps it, and then sends one Exit on the returned channel and closes it. It returns the
// command's pid.
func StartWaited(exe, dir string, args []string, logPath, origin string) (int, <-chan Exit, error) {
	cmd, err := start(exe, dir, args, logPath, origin)
	if err != nil {
		return 0, nil, err
	}
	exited := make(chan Exit, 1)
	go func() {
		defer close(exited)
		err := cmd.Wait()
		var exitErr *exec.ExitError
		switch {
		case err == nil, errors.As(err, &exitErr):
			exited <- Exit{Code: cmd.ProcessState.ExitCode()}
		default:
			exited <- Exit{Code: -1, Err: fmt.Errorf("wait for mill %v (pid %d): %w", args, cmd.Process.Pid, err)}
		}
	}()
	return cmd.Process.Pid, exited, nil
}

// start starts exe with args in dir in its own session, with stdin /dev/null, stdout and
// stderr appended to logPath and store.OpOriginEnv set to origin.
func start(exe, dir string, args []string, logPath, origin string) (*exec.Cmd, error) {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return nil, fmt.Errorf("create the log directory of %s: %w", logPath, err)
	}
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open the log %s: %w", logPath, err)
	}
	defer log.Close() // the child holds its own descriptor
	null, err := os.Open(os.DevNull)
	if err != nil {
		return nil, fmt.Errorf("open %s for stdin: %w", os.DevNull, err)
	}
	defer null.Close()
	cmd := exec.Command(exe, args...)
	cmd.Dir = dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = null, log, log
	cmd.SysProcAttr = detachAttr()
	setOrigin(cmd, origin)
	setEnv(cmd, RunLogEnv, logPath)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start mill %v: %w", args, err)
	}
	return cmd, nil
}

// RunLogEnv names the variable that carries the path of the detached run's log to the child;
// the run records it in its run lock.
const RunLogEnv = "MILL_RUN_LOG"

// setEnv sets name=value in cmd's environment, replacing an inherited value. Call it after
// setOrigin or after setting cmd.Dir.
func setEnv(cmd *exec.Cmd, name, value string) {
	prefix := name + "="
	env := slices.DeleteFunc(cmd.Environ(), func(kv string) bool { return strings.HasPrefix(kv, prefix) })
	cmd.Env = append(env, prefix+value)
}

// setOrigin gives cmd the inherited environment with store.OpOriginEnv set to origin,
// replacing an inherited value. Call it after setting cmd.Dir: cmd.Environ sets PWD from it.
func setOrigin(cmd *exec.Cmd, origin string) {
	prefix := store.OpOriginEnv + "="
	env := slices.DeleteFunc(cmd.Environ(), func(kv string) bool { return strings.HasPrefix(kv, prefix) })
	cmd.Env = append(env, prefix+origin)
}
