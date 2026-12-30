//go:build !unix

package host

import (
	"fmt"
	"runtime"
	"time"
)

// StopGrace is the default time StopTree gives the processes of a tree to exit after SIGTERM.
const StopGrace = 2 * time.Second

// StopTree fails: this platform has no process groups to stop a tree by.
func StopTree(rootPID int, grace, poll time.Duration) error {
	return fmt.Errorf("stop the process tree of %d: mill cannot stop process trees on %s: stop the processes by hand", rootPID, runtime.GOOS)
}
