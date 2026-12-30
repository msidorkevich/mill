//go:build unix

package runner

import (
	"os/exec"
	"syscall"

	"github.com/msidorkevich/mill/internal/host"
)

// fsgSysProcAttr makes the fake's shell the leader of a new process group.
func fsgSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// fsgCancel returns the cmd.Cancel of the fake's shell: it stops the shell's whole process
// tree, including children that moved to a session of their own.
func fsgCancel(cmd *exec.Cmd) func() error {
	return func() error {
		return host.StopTree(cmd.Process.Pid, host.StopGrace, host.ReapPoll)
	}
}
