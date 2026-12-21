//go:build linux

package detach

import "syscall"

// getsid returns the session id of pid, or of the caller for 0. The syscall package has no
// Getsid on linux, so the system call is made directly.
func getsid(pid int) (int, error) {
	sid, _, errno := syscall.RawSyscall(syscall.SYS_GETSID, uintptr(pid), 0, 0)
	if errno != 0 {
		return 0, errno
	}
	return int(sid), nil
}
