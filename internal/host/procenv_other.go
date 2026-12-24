//go:build unix && !darwin && !linux

package host

import (
	"fmt"
	"runtime"
)

// MarkedProcesses fails: this platform cannot read process environments.
func MarkedProcesses(marker string) ([]Leftover, error) {
	return markedProcessesFrom("", marker)
}

// markedProcessesFrom is MarkedProcesses with its source injected; there is none here.
func markedProcessesFrom(_, marker string) ([]Leftover, error) {
	return nil, fmt.Errorf("find processes of attempt %s: mill cannot read process environments on %s: stop leftover processes by hand", marker, runtime.GOOS)
}

// ProcessTable fails: this platform cannot read process environments.
func ProcessTable(marker string) (map[int]ProcInfo, error) {
	return processTableFrom("", marker)
}

// processTableFrom is ProcessTable with its source injected; there is none here.
func processTableFrom(_, marker string) (map[int]ProcInfo, error) {
	return nil, fmt.Errorf("list processes of attempt %s: mill cannot read process environments on %s: stop leftover processes by hand", marker, runtime.GOOS)
}
