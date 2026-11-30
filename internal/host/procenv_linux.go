package host

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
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
