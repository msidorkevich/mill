//go:build !unix

package runner

import (
	"os/exec"
	"syscall"
)

// fsgSysProcAttr is nil where there are no process groups.
func fsgSysProcAttr() *syscall.SysProcAttr { return nil }

// fsgCancel returns the cmd.Cancel of the fake's shell: it kills the shell, as there is no
// process tree to stop here. The process is looked up at cancel time, as cmd.Cancel is set
// before cmd.Start.
func fsgCancel(cmd *exec.Cmd) func() error {
	return func() error { return cmd.Process.Kill() }
}
