package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/store"
)

// CommandRunner runs mill commands on behalf of the TUI.
type CommandRunner interface {
	// Capture runs a short read command in dir and returns its output and exit code. err is set
	// only when the command could not be run or waited on; a non-zero exit is reported in code.
	Capture(ctx context.Context, dir string, args []string) (stdout, stderr string, code int, err error)
	// Start starts a long command in dir whose stdout and stderr stream to out.
	Start(dir string, args []string, out io.Writer) (Proc, error)
	// StartDetached starts a command in dir that outlives the dashboard: it runs in its own
	// session, its output is appended to logPath, and the dashboard neither waits for it nor
	// signals it. origin is the command's store.OpOriginEnv value (a store.OpOrigin constant);
	// Capture and Start always use store.OpOriginDashboard. pid is the started process's id.
	StartDetached(dir string, args []string, logPath, origin string) (pid int, err error)
}

// Proc is a command started by CommandRunner.Start.
type Proc interface {
	// Interrupt sends SIGINT.
	Interrupt() error
	// Wait waits for the command to exit and returns its exit code. err is set only when the
	// command could not be waited on; a non-zero exit is reported in the code.
	Wait() (int, error)
	// Args returns the mill arguments the command was started with.
	Args() []string
}

// ExecRunner runs the mill executable in the directory of each call: the repository of the
// goal or task the command acts on.
type ExecRunner struct {
	Exe string // path of the mill executable
	Dir string // the start repository's root: commands with an empty dir run here
}

// NewExecRunner returns a runner for the running mill binary (os.Executable) in dir.
func NewExecRunner(dir string) (*ExecRunner, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find the mill executable: %w", err)
	}
	return &ExecRunner{Exe: exe, Dir: dir}, nil
}

// Capture implements CommandRunner.
func (r *ExecRunner) Capture(ctx context.Context, dir string, args []string) (string, string, int, error) {
	cmd := exec.CommandContext(ctx, r.Exe, args...)
	cmd.Dir = r.dir(dir)
	setOrigin(cmd, store.OpOriginDashboard)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	code, err := exitCode(cmd.Run())
	return out.String(), errb.String(), code, err
}

// Start implements CommandRunner.
func (r *ExecRunner) Start(dir string, args []string, out io.Writer) (Proc, error) {
	cmd := exec.Command(r.Exe, args...)
	cmd.Dir = r.dir(dir)
	cmd.Stdout, cmd.Stderr = out, out
	setOrigin(cmd, store.OpOriginDashboard)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start mill %v: %w", args, err)
	}
	return &execProc{cmd: cmd, args: append([]string(nil), args...)}, nil
}

// StartDetached implements CommandRunner.
func (r *ExecRunner) StartDetached(dir string, args []string, logPath, origin string) (int, error) {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return 0, fmt.Errorf("create the log directory of %s: %w", logPath, err)
	}
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return 0, fmt.Errorf("open the log %s: %w", logPath, err)
	}
	defer log.Close() // the child holds its own descriptor
	null, err := os.Open(os.DevNull)
	if err != nil {
		return 0, fmt.Errorf("open %s for stdin: %w", os.DevNull, err)
	}
	defer null.Close()
	cmd := exec.Command(r.Exe, args...)
	cmd.Dir = r.dir(dir)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = null, log, log
	cmd.SysProcAttr = detachAttr()
	setOrigin(cmd, origin)
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start mill %v: %w", args, err)
	}
	pid := cmd.Process.Pid
	if err := cmd.Process.Release(); err != nil {
		return pid, fmt.Errorf("release mill %v (pid %d): %w", args, pid, err)
	}
	return pid, nil
}

// dir returns the directory a command runs in: dir, or the start repository when it is "".
func (r *ExecRunner) dir(dir string) string {
	if dir == "" {
		return r.Dir
	}
	return dir
}

// setOrigin gives cmd the dashboard's environment with store.OpOriginEnv set to origin,
// replacing an inherited value. Call it after setting cmd.Dir: cmd.Environ sets PWD from it.
func setOrigin(cmd *exec.Cmd, origin string) {
	prefix := store.OpOriginEnv + "="
	env := slices.DeleteFunc(cmd.Environ(), func(kv string) bool { return strings.HasPrefix(kv, prefix) })
	cmd.Env = append(env, prefix+origin)
}

type execProc struct {
	cmd  *exec.Cmd
	args []string
}

func (p *execProc) Interrupt() error { return p.cmd.Process.Signal(os.Interrupt) }
func (p *execProc) Wait() (int, error) {
	return exitCode(p.cmd.Wait())
}
func (p *execProc) Args() []string { return p.args }

// exitCode turns an exec error into an exit code; only failures to run stay errors.
func exitCode(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil // -1 when a signal ended the process
	}
	return -1, err
}
