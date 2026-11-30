//go:build unix && !darwin && !linux

package host

import (
	"fmt"
	"runtime"
	"time"
)

// DescendantGroups fails: this platform cannot list process groups.
func DescendantGroups(rootPID int) ([]int, error) {
	return nil, fmt.Errorf("find process groups under process %d: mill cannot list process groups on %s: stop leftover processes by hand", rootPID, runtime.GOOS)
}

// GroupProcesses fails: this platform cannot list process groups.
func GroupProcesses(pgids []int, since time.Time) ([]Leftover, error) {
	return nil, fmt.Errorf("find processes of process groups %v: mill cannot list process groups on %s: stop leftover processes by hand", pgids, runtime.GOOS)
}
