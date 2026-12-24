//go:build unix

package host

import (
	"errors"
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
// not seen before; onErr is called only for the first failure to read rootPID's start time
// or to take a sample, and sampling goes on.
func StartGroupWatch(rootPID int, interval time.Duration, onGroup func(pgid int, since time.Time), onErr func(error)) *GroupWatch {
	// The watch counts from the start of rootPID, not from now: the caller gets here some time
	// after it started the process, and a child the process started meanwhile would look older
	// than the watch and never be reaped once a second had begun in between.
	since, err := watchSince(rootPID)
	if err != nil {
		onErr(err)
		onErr = func(error) {}
	}
	return startGroupWatch(since, func() ([]int, error) { return DescendantGroups(rootPID) }, interval, onGroup, onErr)
}

// startGroupWatch is StartGroupWatch with the start time and the sample source injected.
func startGroupWatch(since time.Time, sample func() ([]int, error), interval time.Duration, onGroup func(pgid int, since time.Time), onErr func(error)) *GroupWatch {
	if interval <= 0 {
		interval = GroupSampleInterval
	}
	w := &GroupWatch{
		since: since.Truncate(time.Second),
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

// watchSince returns the time process pid started. When the process is gone, so that it has
// no descendants to watch, or when its start time cannot be read, it is the current time.
func watchSince(pid int) (time.Time, error) {
	now := time.Now()
	pgid, err := syscall.Getpgid(pid)
	if errors.Is(err, syscall.ESRCH) {
		return now, nil
	}
	if err != nil {
		return now, fmt.Errorf("read the start time of process %d: %w", pid, err)
	}
	procs, err := ListGroupProcesses([]int{pgid})
	if err != nil {
		return now, fmt.Errorf("read the start time of process %d: %w", pid, err)
	}
	for _, p := range procs {
		if p.PID == pid {
			return p.Start, nil
		}
	}
	return now, nil
}

// Since returns the time the watched process started, truncated to the second: processes in
// the watched groups that started at or after it belong to the watched process.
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

// GroupProcess is a live process in one of the listed process groups.
type GroupProcess struct {
	PID     int
	PGID    int
	Start   time.Time // may read up to a second early: the source has whole seconds
	Command string    // base name of the executable
}

// startedAtOrAfter reports whether p started at or after since, allowing for its start time
// reading up to a second early.
func (p GroupProcess) startedAtOrAfter(since time.Time) bool {
	return p.Start.Add(time.Second).After(since)
}

// GroupProcesses lists the live processes of the current user in one of pgids that started
// at or after since, never this process.
func GroupProcesses(pgids []int, since time.Time) ([]Leftover, error) {
	procs, err := ListGroupProcesses(pgids)
	if err != nil {
		return nil, err
	}
	ls := []Leftover{}
	for _, p := range procs {
		if p.startedAtOrAfter(since) {
			ls = append(ls, Leftover{PID: p.PID, Command: p.Command})
		}
	}
	return ls, nil
}

// GroupProcessesWithin lists the live processes of the current user in one of pgids that
// started within [since, until], never this process. A group whose leader (pid == pgid) is
// alive and started outside that window is skipped whole: its id was reused by a process
// that has nothing to do with the one the group was recorded for.
func GroupProcessesWithin(pgids []int, since, until time.Time) ([]Leftover, error) {
	procs, err := ListGroupProcesses(pgids)
	if err != nil {
		return nil, err
	}
	return withinWindow(procs, since, until), nil
}

// withinWindow returns the processes of procs that started within [since, until], without
// every member of a group whose leader is among procs and started outside it.
func withinWindow(procs []GroupProcess, since, until time.Time) []Leftover {
	in := func(p GroupProcess) bool { return p.startedAtOrAfter(since) && !p.Start.After(until) }
	reused := map[int]bool{}
	for _, p := range procs {
		if p.PID == p.PGID && !in(p) {
			reused[p.PGID] = true
		}
	}
	ls := []Leftover{}
	for _, p := range procs {
		if !reused[p.PGID] && in(p) {
			ls = append(ls, Leftover{PID: p.PID, Command: p.Command})
		}
	}
	return ls
}

// ReapGroupsWithin is ReapGroups for processes that started within [since, until], as
// GroupProcessesWithin finds them: crash recovery's reap, which may run long after the
// groups were recorded, when their ids may have been reused.
func ReapGroupsWithin(pgids []int, since, until time.Time, grace, poll time.Duration) ([]Leftover, error) {
	list := func() ([]Leftover, error) { return GroupProcessesWithin(pgids, since, until) }
	found, err := list()
	if err != nil {
		return nil, fmt.Errorf("reap leftover process groups: %w", err)
	}
	for i := range found {
		found[i].Found = "group"
	}
	if errs := reapFound(found, list, grace, poll); errs != nil {
		return found, fmt.Errorf("reap leftover processes of process groups %v: %w: stop them by hand with kill", pgids, errs)
	}
	return found, nil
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

// ReapAttemptGroups is ReapGroups for only the processes of the attempt whose worker had pid
// rootPID: of the processes GroupProcesses finds, it keeps those attemptOwned accepts, with
// the environment states and parent chains of ProcessTable(marker), and reaps them. A
// process whose group id was recycled by an unrelated process is left alone. It returns the
// processes found at the start, with Found "marker" or "parent". An empty marker fails.
func ReapAttemptGroups(pgids []int, since time.Time, marker string, rootPID int, grace, poll time.Duration) ([]Leftover, error) {
	return reapAttemptGroups(pgids, func() ([]Leftover, error) { return GroupProcesses(pgids, since) }, marker, rootPID, grace, poll)
}

// ReapAttemptGroupsWithin is ReapAttemptGroups for processes that started within
// [since, until], as GroupProcessesWithin finds them.
func ReapAttemptGroupsWithin(pgids []int, since, until time.Time, marker string, rootPID int, grace, poll time.Duration) ([]Leftover, error) {
	return reapAttemptGroups(pgids, func() ([]Leftover, error) { return GroupProcessesWithin(pgids, since, until) }, marker, rootPID, grace, poll)
}

// reapAttemptGroups reaps the processes of group that attemptOwned accepts, checking the
// same filter during the grace.
func reapAttemptGroups(pgids []int, group func() ([]Leftover, error), marker string, rootPID int, grace, poll time.Duration) ([]Leftover, error) {
	if marker == "" {
		return nil, fmt.Errorf("reap leftover processes of process groups %v: no attempt marker given: pass the marker the attempt was started with", pgids)
	}
	list := func() ([]Leftover, error) {
		ls, err := group()
		if err != nil {
			return nil, err
		}
		if len(ls) == 0 {
			return ls, nil
		}
		all, err := ProcessTable(marker)
		if err != nil {
			return nil, err
		}
		procs := []ProcInfo{}
		for _, l := range ls {
			// A process missing from the table has exited since the group was listed.
			if p, ok := all[l.PID]; ok {
				procs = append(procs, p)
			}
		}
		return attemptOwned(procs, all, rootPID), nil
	}
	found, err := list()
	if err != nil {
		return nil, fmt.Errorf("reap leftover process groups: %w", err)
	}
	if errs := reapFound(found, list, grace, poll); errs != nil {
		return found, fmt.Errorf("reap leftover processes of process groups %v: %w: stop them by hand with kill", pgids, errs)
	}
	return found, nil
}
