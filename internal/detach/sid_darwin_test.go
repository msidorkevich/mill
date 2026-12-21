//go:build darwin

package detach

import "syscall"

// getsid returns the session id of pid, or of the caller for 0.
func getsid(pid int) (int, error) { return syscall.Getsid(pid) }
