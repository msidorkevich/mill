package host

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// MarkedProcesses lists the live processes of the current user whose environment holds
// exactly AttemptEnv=marker, never this process.
func MarkedProcesses(marker string) ([]Leftover, error) {
	return markedProcessesFrom("/proc", marker)
}

// markedProcessesFrom is MarkedProcesses with the proc file system root injected.
func markedProcessesFrom(proc, marker string) ([]Leftover, error) {
	entries, err := os.ReadDir(proc)
	if err != nil {
		return nil, fmt.Errorf("list processes in %s: %w", proc, err)
	}
	uid := uint32(os.Getuid())
	ls := []Leftover{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 || pid == os.Getpid() {
			continue
		}
		dir := filepath.Join(proc, e.Name())
		fi, err := os.Stat(dir)
		if err != nil {
			continue // gone
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != uid {
			continue
		}
		// A zombie's environment reads as empty; an unreadable one is skipped.
		env, err := os.ReadFile(filepath.Join(dir, "environ"))
		if err != nil || !hasMarker(strings.Split(string(env), "\x00"), marker) {
			continue
		}
		if stat, err := os.ReadFile(filepath.Join(dir, "stat")); err != nil || procZombie(string(stat)) {
			continue
		}
		comm, err := os.ReadFile(filepath.Join(dir, "comm"))
		if err != nil {
			continue // gone
		}
		ls = append(ls, Leftover{PID: pid, Command: filepath.Base(strings.TrimSpace(string(comm)))})
	}
	slices.SortFunc(ls, func(a, b Leftover) int { return a.PID - b.PID })
	return ls, nil
}

// procZombie reports whether a /proc/<pid>/stat line is of a zombie or dead process. The
// state follows the parenthesised name, which may itself hold parentheses.
func procZombie(stat string) bool {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return false
	}
	f := strings.Fields(stat[i+1:])
	return len(f) > 0 && (f[0] == "Z" || f[0] == "X")
}

// ProcessTable lists the live processes of the current user by pid, with their parent,
// group, start time, name and what their environment shows about AttemptEnv=marker. Zombies
// and exiting processes are left out.
func ProcessTable(marker string) (map[int]ProcInfo, error) {
	return processTableFrom("/proc", marker)
}

// processTableFrom is ProcessTable with the proc file system root injected. A process that
// exits while it is read is skipped; an environment that cannot be read is EnvHidden; any
// other read failure is an error.
func processTableFrom(proc, marker string) (map[int]ProcInfo, error) {
	entries, err := os.ReadDir(proc)
	if err != nil {
		return nil, fmt.Errorf("list processes in %s: %w", proc, err)
	}
	boot, err := procBootTime(proc)
	if err != nil {
		return nil, err
	}
	hz := procClockTicks(proc)
	uid := uint32(os.Getuid())
	all := map[int]ProcInfo{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		dir := filepath.Join(proc, e.Name())
		fi, err := os.Stat(dir)
		if procGone(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read process %d: %w", pid, err)
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != uid {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, "stat"))
		if procGone(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read process %d: %w", pid, err)
		}
		stat := string(data)
		pgid, ticks, zombie, err := procStatGroupStart(stat)
		if err != nil {
			return nil, fmt.Errorf("read process %d: %w", pid, err)
		}
		if zombie {
			continue
		}
		// procStatGroupStart has checked the line: the name is in parentheses and the
		// parent (field 4) follows the state.
		open, closing := strings.IndexByte(stat, '('), strings.LastIndexByte(stat, ')')
		ppid, err := strconv.Atoi(strings.Fields(stat[closing+1:])[1])
		if err != nil || open < 0 || open > closing {
			return nil, fmt.Errorf("read process %d: unexpected stat line %q", pid, stat)
		}
		env := EnvHidden
		data, err = os.ReadFile(filepath.Join(dir, "environ"))
		if procGone(err) {
			continue
		}
		if err == nil {
			env = EnvUnmarked
			if hasMarker(strings.Split(string(data), "\x00"), marker) {
				env = EnvMarked
			}
		}
		start := boot.Add(time.Duration(ticks/hz)*time.Second + time.Duration(ticks%hz)*time.Second/time.Duration(hz))
		all[pid] = ProcInfo{PID: pid, PPID: ppid, PGID: pgid, Start: start, Command: stat[open+1 : closing], Env: env}
	}
	return all, nil
}
