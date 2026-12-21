//go:build unix

package detach

import "syscall"

// detachAttr puts a detached command in its own session, so it has no controlling terminal and
// neither the dashboard's quit nor a terminal hangup reaches it.
func detachAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }
