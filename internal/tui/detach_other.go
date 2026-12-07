//go:build !unix

package tui

import "syscall"

// detachAttr has no session to create outside unix: the command only runs unattended.
func detachAttr() *syscall.SysProcAttr { return nil }
