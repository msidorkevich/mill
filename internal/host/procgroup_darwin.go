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

// DescendantGroups returns the sorted, unique process groups of the current user's
// descendants of rootPID, without mill's own group and rootPID's group. It runs ps once.
func DescendantGroups(rootPID int) ([]int, error) {
	return descendantGroupsFrom("ps", rootPID)
}

// ListGroupProcesses lists the live processes of the current user in one of pgids, with
// their start times, never this process. It runs ps once.
func ListGroupProcesses(pgids []int) ([]GroupProcess, error) {
	return listGroupProcessesFrom("ps", pgids)
}

// lstartLayout is the layout of ps's lstart column in the C locale.
const lstartLayout = "Mon Jan 2 15:04:05 2006"

// listGroupProcessesFrom is ListGroupProcesses with the ps binary injected. One ps call
// lists the group, owner, state, start time and name of every process. Start times are
// truncated to the second.
func listGroupProcessesFrom(ps string, pgids []int) ([]GroupProcess, error) {
	ls := []GroupProcess{}
	if len(pgids) == 0 {
		return ls, nil
	}
	cmd := exec.Command(ps, "-Aww", "-o", "pid=,pgid=,uid=,stat=,lstart=,comm=")
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list processes of process groups with ps -A: %w", err)
	}
	uid := os.Getuid()
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		// pid pgid uid stat, five lstart fields, then comm, which may hold spaces.
		if len(f) < 10 {
			return nil, fmt.Errorf("list processes of process groups with ps -A: unexpected output %q", line)
		}
		var n [3]int
		for i := range n {
			v, err := strconv.Atoi(f[i])
			if err != nil {
				return nil, fmt.Errorf("list processes of process groups with ps -A: unexpected output %q", line)
			}
			n[i] = v
		}
		pid, pgid, puid := n[0], n[1], n[2]
		if pid == os.Getpid() || puid != uid || !slices.Contains(pgids, pgid) || strings.HasPrefix(f[3], "Z") {
			continue
		}
		start, err := time.ParseInLocation(lstartLayout, strings.Join(f[4:9], " "), time.Local)
		if err != nil {
			return nil, fmt.Errorf("list processes of process groups with ps -A: read the start time of process %d: %w", pid, err)
		}
		comm := strings.TrimSpace(line)
		for _, field := range f[:9] {
			comm = strings.TrimSpace(comm[strings.Index(comm, field)+len(field):])
		}
		ls = append(ls, GroupProcess{PID: pid, PGID: pgid, Start: start, Command: filepath.Base(comm)})
	}
	slices.SortFunc(ls, func(a, b GroupProcess) int { return a.PID - b.PID })
	return ls, nil
}
