//go:build !unix

package runner

import "syscall"

// fsgSysProcAttr is nil where there are no process groups.
func fsgSysProcAttr() *syscall.SysProcAttr { return nil }
