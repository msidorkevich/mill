//go:build unix

package host

import (
	"errors"
	"fmt"
	"slices"
	"syscall"
	"time"
)

// StopGrace is the default time StopTree gives the processes of a tree to exit after SIGTERM.
const StopGrace = 2 * time.Second

// StopTree stops process rootPID and every descendant of it, including those that moved to a
// process group or session of their own. Before it sends any signal it lists the processes
// of the current user once and collects rootPID's group and every descendant found through
// the parent links. It sends SIGTERM to rootPID's group, to each group whose leader is
// rootPID or a descendant, and on its own to each descendant whose group leader is not in the
// tree, so an unrelated group is never signalled. Once none of the collected processes is
// alive (a zombie counts as gone), checked every poll, or once grace has passed, the groups
// and processes still alive get SIGKILL. A process that is already gone is not an error.
func StopTree(rootPID int, grace, poll time.Duration) error {
	return stopTree(rootPID, grace, poll, rclkReal, func() (map[int]ProcInfo, error) { return ProcessTable("") })
}

// stopTreeTarget is what stopTree signals: the process groups and the single processes.
type stopTreeTarget struct {
	groups []int
	pids   []int
}

// stopTree is StopTree waiting out the grace on clk, with the process listing injected.
func stopTree(rootPID int, grace, poll time.Duration, clk rclkClock, table func() (map[int]ProcInfo, error)) error {
	if rootPID <= 0 {
		return fmt.Errorf("stop process tree: invalid root pid %d", rootPID)
	}
	all, err := table()
	if err != nil {
		return fmt.Errorf("stop the process tree of %d: %w: stop it by hand with kill", rootPID, err)
	}
	rootGroup := -1
	if p, ok := all[rootPID]; ok {
		rootGroup = p.PGID
	} else if g, err := syscall.Getpgid(rootPID); err == nil {
		// The root is a zombie: its group may still hold live processes.
		rootGroup = g
	} else if !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("stop the process tree of %d: read its process group: %w: stop it by hand with kill", rootPID, err)
	}
	tree := stopTreeMembers(all, rootPID)
	target := stopTreeTargets(all, tree, rootPID, rootGroup, syscall.Getpgrp())
	collected := map[int]ProcInfo{}
	for pid, p := range all {
		if tree[pid] || slices.Contains(target.groups, p.PGID) {
			collected[pid] = p
		}
	}

	var errs []error
	signal := func(pid int, sig syscall.Signal, what string) {
		if err := syscall.Kill(pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			errs = append(errs, fmt.Errorf("send %v to %s: %w", sig, what, err))
		}
	}
	for _, g := range target.groups {
		signal(-g, syscall.SIGTERM, fmt.Sprintf("process group %d", g))
	}
	for _, pid := range target.pids {
		signal(pid, syscall.SIGTERM, fmt.Sprintf("process %d", pid))
	}

	alive := stopTreeSorted(collected)
	deadline := clk.now().Add(grace)
	for len(alive) > 0 && clk.now().Before(deadline) {
		clk.sleep(min(poll, deadline.Sub(clk.now())))
		now, err := table()
		if err != nil {
			// Unable to tell who is left, so every collected process gets SIGKILL.
			errs = append(errs, fmt.Errorf("check the processes of the tree: %w", err))
			alive = stopTreeSorted(collected)
			break
		}
		alive = slices.DeleteFunc(alive, func(pid int) bool {
			p, ok := now[pid]
			// A pid with another start time was reused by a new process.
			return !ok || !p.Start.Equal(collected[pid].Start)
		})
	}
	if len(alive) == 0 {
		return errors.Join(errs...)
	}
	killed := []int{}
	for _, g := range target.groups {
		if slices.ContainsFunc(alive, func(pid int) bool { return collected[pid].PGID == g }) {
			if err := killGroup(g, syscall.Kill, groupLiveMembers); err != nil {
				errs = append(errs, err)
			}
			killed = append(killed, g)
		}
	}
	for _, pid := range alive {
		if !slices.Contains(killed, collected[pid].PGID) {
			signal(pid, syscall.SIGKILL, fmt.Sprintf("process %d", pid))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("stop the process tree of %d: %w: pids %v were still alive: stop them by hand with kill", rootPID, err, alive)
	}
	return nil
}

// stopTreeMembers returns rootPID and every process of all that descends from it through the
// parent links.
func stopTreeMembers(all map[int]ProcInfo, rootPID int) map[int]bool {
	children := map[int][]int{}
	for pid, p := range all {
		children[p.PPID] = append(children[p.PPID], pid)
	}
	tree := map[int]bool{rootPID: true}
	queue := []int{rootPID}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		for _, c := range children[pid] {
			if !tree[c] {
				tree[c] = true
				queue = append(queue, c)
			}
		}
	}
	return tree
}

// stopTreeTargets returns the groups and single processes to signal for tree: rootGroup
// (none when it is -1) and each group whose leader is in tree, never the group own of the
// caller, and on their own the processes of tree in none of those groups.
func stopTreeTargets(all map[int]ProcInfo, tree map[int]bool, rootPID, rootGroup, own int) stopTreeTarget {
	var t stopTreeTarget
	if rootGroup > 0 && rootGroup != own {
		t.groups = append(t.groups, rootGroup)
	}
	for pid := range tree {
		if p, ok := all[pid]; ok && p.PGID > 0 && p.PGID != own && tree[p.PGID] {
			t.groups = append(t.groups, p.PGID)
		}
	}
	slices.Sort(t.groups)
	t.groups = slices.Compact(t.groups)
	for pid := range tree {
		// A root that is gone or a zombie is not in all and needs no signal of its own.
		if p, ok := all[pid]; ok && !slices.Contains(t.groups, p.PGID) {
			t.pids = append(t.pids, pid)
		}
	}
	slices.Sort(t.pids)
	return t
}

// stopTreeSorted returns the sorted pids of procs.
func stopTreeSorted(procs map[int]ProcInfo) []int {
	pids := make([]int, 0, len(procs))
	for pid := range procs {
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	return pids
}
