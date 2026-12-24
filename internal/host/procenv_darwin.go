package host

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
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

// ProcessTable lists the live processes of the current user by pid, with their parent,
// group, start time, name and what their environment shows about AttemptEnv=marker. Zombies
// and exiting processes are left out. It runs ps once.
func ProcessTable(marker string) (map[int]ProcInfo, error) {
	return processTableFrom("ps", marker)
}

// processTableFrom is ProcessTable with the ps binary injected. ps -E appends the
// environment to the arguments and shows none when it cannot read it, as for Apple platform
// binaries. An environment counts as read when a word after the first is a NAME=value entry.
// Start times are truncated to the second.
func processTableFrom(ps, marker string) (map[int]ProcInfo, error) {
	cmd := exec.Command(ps, "-E", "-x", "-ww", "-o", "pid=,ppid=,pgid=,stat=,lstart=,command=")
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list processes with ps -E -x: %w", err)
	}
	all := map[int]ProcInfo{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		// pid ppid pgid stat, five lstart fields, then the command and its environment.
		if len(f) < 10 {
			return nil, fmt.Errorf("list processes with ps -E -x: unexpected output %q", line)
		}
		var n [3]int
		for i := range n {
			v, err := strconv.Atoi(f[i])
			if err != nil || v < 0 {
				return nil, fmt.Errorf("list processes with ps -E -x: unexpected output %q", line)
			}
			n[i] = v
		}
		// A zombie (state Z) or a process on its way out (flag E) is left out, as
		// MarkedProcesses does.
		if strings.HasPrefix(f[3], "Z") || strings.Contains(f[3], "E") {
			continue
		}
		start, err := time.ParseInLocation(lstartLayout, strings.Join(f[4:9], " "), time.Local)
		if err != nil {
			return nil, fmt.Errorf("list processes with ps -E -x: read the start time of process %d: %w", n[0], err)
		}
		words := f[9:]
		env := EnvHidden
		switch {
		case hasMarker(words[1:], marker):
			env = EnvMarked
		case slices.ContainsFunc(words[1:], psEnvEntry):
			env = EnvUnmarked
		}
		all[n[0]] = ProcInfo{PID: n[0], PPID: n[1], PGID: n[2], Start: start, Command: filepath.Base(words[0]), Env: env}
	}
	return all, nil
}

// psEnvEntry reports whether word has the form NAME=value of an environment entry.
func psEnvEntry(word string) bool {
	name, _, ok := strings.Cut(word, "=")
	if !ok || name == "" || name[0] >= '0' && name[0] <= '9' {
		return false
	}
	for _, c := range name {
		if c != '_' && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
