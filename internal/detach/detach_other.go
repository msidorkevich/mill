//go:build !unix

package detach

import "syscall"

// detachAttr has no session to create outside unix: the command only runs unattended.
func detachAttr() *syscall.SysProcAttr { return nil }
