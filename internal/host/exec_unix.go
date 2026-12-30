//go:build unix

package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// Exec runs workers as plain subprocesses, each in its own process group (HO2).
type Exec struct{}

// NewExec returns the exec host.
func NewExec() *Exec { return &Exec{} }

// Name implements Host.
func (*Exec) Name() string { return "exec" }

// Start implements Host.
func (*Exec) Start(ctx context.Context, spec ProcSpec) (Handle, error) {
	if len(spec.Argv) == 0 {
		return nil, errors.New("exec host: empty argv")
	}
	cmd := exec.CommandContext(ctx, spec.Argv[0], spec.Argv[1:]...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	if cmd.Env == nil {
		cmd.Env = []string{} // nil would inherit mill's environment
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// A cancelled worker gets StopGrace to exit, then its whole tree is killed.
	cmd.Cancel = func() error { return StopTree(cmd.Process.Pid, StopGrace, ReapPoll) }
	// Wait gives up on a worker that outlives the stop by this much and kills it, so a
	// cancelled worker can never hang Wait.
	cmd.WaitDelay = 2 * StopGrace

	var files []*os.File
	closeAll := func() {
		for _, f := range files {
			f.Close()
		}
	}
	if spec.StdinPath != "" {
		f, err := os.Open(spec.StdinPath)
		if err != nil {
			return nil, fmt.Errorf("exec host: stdin: %w", err)
		}
		files = append(files, f)
		cmd.Stdin = f
	}
	for _, out := range []struct {
		path string
		dst  *io.Writer
	}{{spec.StdoutPath, &cmd.Stdout}, {spec.StderrPath, &cmd.Stderr}} {
		if out.path == "" {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(out.path), 0o755); err != nil {
			closeAll()
			return nil, err
		}
		f, err := os.Create(out.path)
		if err != nil {
			closeAll()
			return nil, fmt.Errorf("exec host: %w", err)
		}
		files = append(files, f)
		*out.dst = f
	}

	if err := cmd.Start(); err != nil {
		closeAll()
		return nil, fmt.Errorf("exec host: start %s: %w", spec.Argv[0], err)
	}
	return &execHandle{cmd: cmd, close: closeAll, members: groupMembers, kill: KillGroup}, nil
}

type execHandle struct {
	cmd   *exec.Cmd
	close func()
	// members lists the live processes in a process group; kill signals the group.
	members func(pgid int) ([]GroupProcess, error)
	kill    func(pgid int) error
}

// groupMembers lists the live processes of process group pgid.
func groupMembers(pgid int) ([]GroupProcess, error) { return ListGroupProcesses([]int{pgid}) }

func (h *execHandle) PID() int { return h.cmd.Process.Pid }

func (h *execHandle) Wait() (Exit, error) {
	err := h.cmd.Wait()
	h.close()
	ex, err := exitOf(err)
	ex.CPU, ex.CPUKnown = cpuOf(h.cmd.ProcessState)
	// Kill anything the process left running in its group (e.g. backgrounded children).
	if kerr := h.killLeftovers(); kerr != nil {
		return ex, errors.Join(err, kerr)
	}
	return ex, err
}

// killLeftovers signals the reaped process's group while it still has live members. A group
// that is empty, or gone by the time it is signalled (ESRCH), is not an error. When the
// members cannot be listed the group is signalled anyway, so no leftover keeps running.
func (h *execHandle) killLeftovers() error {
	pgid := h.cmd.Process.Pid
	procs, lerr := h.members(pgid)
	if lerr == nil && len(procs) == 0 {
		return nil
	}
	if err := h.kill(pgid); err != nil {
		return fmt.Errorf("exec host: stop the processes left in process group %d: %w: stop them by hand with kill", pgid, errors.Join(err, lerr))
	}
	return nil
}

// exitOf turns the error of exec.Cmd.Wait into an Exit; the error is returned only when the
// process's exit could not be read.
func exitOf(err error) (Exit, error) {
	if err == nil {
		return Exit{Code: 0}, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return Exit{Code: -1, Signaled: true}, nil
		}
		return Exit{Code: ee.ExitCode()}, nil
	}
	return Exit{Code: -1}, err
}

// cpuOf returns the user plus system CPU time from the rusage of a reaped process, which
// covers the children it waited for; ok=false when the process was never reaped.
func cpuOf(ps *os.ProcessState) (time.Duration, bool) {
	if ps == nil {
		return 0, false
	}
	if _, ok := ps.SysUsage().(*syscall.Rusage); !ok {
		return 0, false
	}
	return ps.UserTime() + ps.SystemTime(), true
}

// Kill stops the worker's whole process tree: SIGTERM, then SIGKILL after StopGrace.
func (h *execHandle) Kill() error { return StopTree(h.cmd.Process.Pid, StopGrace, ReapPoll) }
