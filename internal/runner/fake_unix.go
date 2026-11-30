//go:build unix

package runner

import "syscall"

// fsgSysProcAttr makes the fake's shell the leader of a new process group.
func fsgSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
