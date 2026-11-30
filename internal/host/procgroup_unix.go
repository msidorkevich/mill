//go:build unix

package host

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// GroupSampleInterval is how often a GroupWatch samples the process groups by default.
const GroupSampleInterval = time.Second

// descendantGroupsFrom is DescendantGroups with the ps binary injected. It runs ps once,
// walks the descendants of rootPID and returns the sorted, unique process groups of those
// owned by the current user, without mill's own group and rootPID's group.
func descendantGroupsFrom(ps string, rootPID int) ([]int, error) {
	out, err := exec.Command(ps, "-Ao", "pid=,ppid=,pgid=,uid=").Output()
	if err != nil {
		return nil, fmt.Errorf("list process groups with ps -A: %w", err)
	}
	type proc struct{ pid, pgid, uid int }
	children := map[int][]proc{}
	rootGroup := -1
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) != 4 {
			return nil, fmt.Errorf("list process groups with ps -A: unexpected output %q", line)
		}
		var n [4]int
		for i, s := range f {
			v, err := strconv.Atoi(s)
			if err != nil || v < 0 {
				return nil, fmt.Errorf("list process groups with ps -A: unexpected output %q", line)
			}
			n[i] = v
		}
		if n[0] == rootPID {
			rootGroup = n[2]
		}
		children[n[1]] = append(children[n[1]], proc{pid: n[0], pgid: n[2], uid: n[3]})
	}
	own, uid := syscall.Getpgrp(), os.Getuid()
	groups := []int{}
	seen := map[int]bool{rootPID: true}
	queue := []int{rootPID}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		for _, c := range children[pid] {
			if seen[c.pid] {
				continue
			}
			seen[c.pid] = true
			queue = append(queue, c.pid)
			if c.uid == uid && c.pgid > 0 && c.pgid != own && c.pgid != rootGroup {
				groups = append(groups, c.pgid)
			}
		}
	}
	slices.Sort(groups)
	return slices.Compact(groups), nil
}

// GroupWatch samples the process groups of a process's descendants in the background.
type GroupWatch struct {
	since time.Time
	stop  chan struct{}
	done  chan struct{}
	once  sync.Once
	mu    sync.Mutex
	seen  []int
}

// StartGroupWatch samples DescendantGroups(rootPID) once immediately and then every
// interval (GroupSampleInterval when 0) until Stop. onGroup is called once for each group
// not seen before; onErr is called only for the first failed sample, and sampling goes on.
func StartGroupWatch(rootPID int, interval time.Duration, onGroup func(pgid int, since time.Time), onErr func(error)) *GroupWatch {
	return startGroupWatch(func() ([]int, error) { return DescendantGroups(rootPID) }, interval, onGroup, onErr)
}

// startGroupWatch is StartGroupWatch with the sample source injected.
func startGroupWatch(sample func() ([]int, error), interval time.Duration, onGroup func(pgid int, since time.Time), onErr func(error)) *GroupWatch {
	if interval <= 0 {
		interval = GroupSampleInterval
	}
	w := &GroupWatch{
		since: time.Now().Truncate(time.Second),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	failed := false
	take := func() {
		groups, err := sample()
		if err != nil {
			if !failed {
				failed = true
				onErr(err)
			}
			return
		}
		for _, g := range groups {
			w.mu.Lock()
			isNew := !slices.Contains(w.seen, g)
			if isNew {
				w.seen = append(w.seen, g)
			}
			w.mu.Unlock()
			if isNew {
				onGroup(g, w.since)
			}
		}
	}
	take()
	go func() {
		defer close(w.done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-w.stop:
				return
			case <-t.C:
				take()
			}
		}
	}()
	return w
}

// Since returns the time the watch started, truncated to the second: processes in the
// watched groups that started at or after it belong to the watched process.
func (w *GroupWatch) Since() time.Time { return w.since }

// Stop ends the sampling, waits for a sample in progress and returns the sorted groups
// seen. Calling it again returns the same groups.
func (w *GroupWatch) Stop() []int {
	w.once.Do(func() { close(w.stop) })
	<-w.done
	w.mu.Lock()
	defer w.mu.Unlock()
	groups := slices.Clone(w.seen)
	slices.Sort(groups)
	return groups
}

// ReapGroups stops every live process of the current user in one of pgids that started at
// or after since: each gets SIGTERM, the rest get SIGKILL once none is left or grace has
// passed, checked every poll. It returns the processes found at the start, with Found
// "group".
func ReapGroups(pgids []int, since time.Time, grace, poll time.Duration) ([]Leftover, error) {
	found, err := GroupProcesses(pgids, since)
	if err != nil {
		return nil, fmt.Errorf("reap leftover process groups: %w", err)
	}
	for i := range found {
		found[i].Found = "group"
	}
	if errs := reapFound(found, func() ([]Leftover, error) { return GroupProcesses(pgids, since) }, grace, poll); errs != nil {
		return found, fmt.Errorf("reap leftover processes of process groups %v: %w: stop them by hand with kill", pgids, errs)
	}
	return found, nil
}
