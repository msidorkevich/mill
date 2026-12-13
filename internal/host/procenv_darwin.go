package host

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// MarkedProcesses lists the live processes of the current user whose environment holds
// exactly AttemptEnv=marker, never this process. macOS does not show the environment of
// Apple platform binaries (such as /bin/sleep), so those are never found.
func MarkedProcesses(marker string) ([]Leftover, error) {
	return markedProcessesFrom("ps", marker)
}

// markedProcessesFrom is MarkedProcesses with the ps binary injected.
func markedProcessesFrom(ps, marker string) ([]Leftover, error) {
	out, err := exec.Command(ps, "-E", "-x", "-ww", "-o", "pid=,command=").Output()
	if err != nil {
		return nil, fmt.Errorf("list process environments with ps -E -x: %w", err)
	}
	var pids []int
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil || pid <= 0 {
			return nil, fmt.Errorf("list process environments with ps -E -x: unexpected output %q", line)
		}
		if pid != os.Getpid() && hasMarker(f[1:], marker) {
			pids = append(pids, pid)
		}
	}
	if len(pids) == 0 {
		return []Leftover{}, nil
	}
	out, err = exec.Command(ps, "-x", "-o", "pid=,stat=,comm=").Output()
	if err != nil {
		return nil, fmt.Errorf("list process names with ps -x: %w", err)
	}
	names := map[int]string{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) < 3 {
			return nil, fmt.Errorf("list process names with ps -x: unexpected output %q", line)
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil {
			return nil, fmt.Errorf("list process names with ps -x: unexpected output %q", line)
		}
		// A zombie (state Z) or a process on its way out (flag E) is no longer a leftover:
		// counting it would report a process as killed that was exiting on its own.
		if strings.HasPrefix(f[1], "Z") || strings.Contains(f[1], "E") {
			continue
		}
		// comm is the executable path, which may hold spaces.
		comm := strings.TrimSpace(line)[len(f[0]):]
		comm = strings.TrimSpace(strings.TrimSpace(comm)[len(f[1]):])
		names[pid] = filepath.Base(comm)
	}
	ls := []Leftover{}
	for _, pid := range pids {
		if name, ok := names[pid]; ok { // gone or a zombie by now otherwise
			ls = append(ls, Leftover{PID: pid, Command: name})
		}
	}
	slices.SortFunc(ls, func(a, b Leftover) int { return a.PID - b.PID })
	return ls, nil
}
