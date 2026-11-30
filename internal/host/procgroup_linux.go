package host

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// DescendantGroups returns the sorted, unique process groups of the current user's
// descendants of rootPID, without mill's own group and rootPID's group. It runs ps once.
func DescendantGroups(rootPID int) ([]int, error) {
	return descendantGroupsFrom("ps", rootPID)
}

// GroupProcesses lists the live processes of the current user in one of pgids that started
// at or after since, never this process.
func GroupProcesses(pgids []int, since time.Time) ([]Leftover, error) {
	return groupProcessesFrom("/proc", pgids, since)
}

// groupProcessesFrom is GroupProcesses with the proc file system root injected. A process
// that exits while it is read is skipped; any other read failure is an error.
func groupProcessesFrom(proc string, pgids []int, since time.Time) ([]Leftover, error) {
	ls := []Leftover{}
	if len(pgids) == 0 {
		return ls, nil
	}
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
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 || pid == os.Getpid() {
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
		stat, err := os.ReadFile(filepath.Join(dir, "stat"))
		if procGone(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read process %d: %w", pid, err)
		}
		pgid, ticks, zombie, err := procStatGroupStart(string(stat))
		if err != nil {
			return nil, fmt.Errorf("read process %d: %w", pid, err)
		}
		if zombie || !slices.Contains(pgids, pgid) {
			continue
		}
		start := boot.Add(time.Duration(ticks/hz)*time.Second + time.Duration(ticks%hz)*time.Second/time.Duration(hz))
		// btime is truncated to the second, so start reads up to a second early.
		if !start.Add(time.Second).After(since) {
			continue
		}
		comm, err := os.ReadFile(filepath.Join(dir, "comm"))
		if procGone(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read process %d: %w", pid, err)
		}
		ls = append(ls, Leftover{PID: pid, Command: filepath.Base(strings.TrimSpace(string(comm)))})
	}
	slices.SortFunc(ls, func(a, b Leftover) int { return a.PID - b.PID })
	return ls, nil
}

// procGone reports whether err means the process exited while it was being read.
func procGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// procStatGroupStart returns the process group (field 5), the start time in clock ticks
// since boot (field 22) and whether the process is a zombie, from a /proc/<pid>/stat line.
// The fields follow the parenthesised name, which may itself hold parentheses.
func procStatGroupStart(stat string) (pgid int, ticks uint64, zombie bool, err error) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, 0, false, fmt.Errorf("unexpected stat line %q", stat)
	}
	f := strings.Fields(stat[i+1:]) // f[0] is field 3
	if len(f) < 20 {
		return 0, 0, false, fmt.Errorf("unexpected stat line %q", stat)
	}
	if pgid, err = strconv.Atoi(f[2]); err != nil {
		return 0, 0, false, fmt.Errorf("unexpected stat line %q", stat)
	}
	if ticks, err = strconv.ParseUint(f[19], 10, 64); err != nil {
		return 0, 0, false, fmt.Errorf("unexpected stat line %q", stat)
	}
	return pgid, ticks, f[0] == "Z" || f[0] == "X", nil
}

// procBootTime reads the boot time (btime) from <proc>/stat.
func procBootTime(proc string) (time.Time, error) {
	data, err := os.ReadFile(filepath.Join(proc, "stat"))
	if err != nil {
		return time.Time{}, fmt.Errorf("read the boot time: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			s, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				return time.Time{}, fmt.Errorf("read the boot time: unexpected line %q in %s", line, filepath.Join(proc, "stat"))
			}
			return time.Unix(s, 0), nil
		}
	}
	return time.Time{}, fmt.Errorf("read the boot time: no btime line in %s", filepath.Join(proc, "stat"))
}

// procClockTicks returns the clock tick rate (AT_CLKTCK) from <proc>/self/auxv, or 100 when
// it cannot be read.
func procClockTicks(proc string) uint64 {
	const atClkTck = 17
	data, err := os.ReadFile(filepath.Join(proc, "self", "auxv"))
	if err != nil {
		return 100
	}
	word := strconv.IntSize / 8
	for len(data) >= 2*word {
		var key, val uint64
		if word == 8 {
			key, val = binary.NativeEndian.Uint64(data), binary.NativeEndian.Uint64(data[8:])
		} else {
			key, val = uint64(binary.NativeEndian.Uint32(data)), uint64(binary.NativeEndian.Uint32(data[4:]))
		}
		if key == atClkTck && val > 0 {
			return val
		}
		if key == 0 {
			break
		}
		data = data[2*word:]
	}
	return 100
}
