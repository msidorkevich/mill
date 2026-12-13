// Package runlock enforces one scheduler per repository: whoever holds the lock is the
// scheduler for that repository, and Held lets other processes probe for it.
//
// The lock is an fcntl write lock (F_SETLK) over the whole file. fcntl locks belong to the
// process, not to the open file, so a child that is still starting up and shares mill's open
// files never keeps the lock alive: it ends exactly when mill ends.
//
// fcntl locks have two traps, both handled here: locks do not conflict inside one process
// (the registry below rejects a second Acquire of the same path), and closing any descriptor
// of the file releases the lock (the file is never reopened while this process holds it).
package runlock

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	heldMu sync.Mutex
	held   = map[string]Scope{}
)

// Scope is what the scheduler holding the lock was started for: one goal, one task, or
// everything (both empty). Joined lists goals added to the run after it started, in join
// order. RunID identifies the holder; AcquireScoped sets it.
type Scope struct {
	Goal, Task string
	Joined     []string
	RunID      string
}

// Goals returns Goal followed by Joined. It is empty for a run of every goal or of a task.
func (sc Scope) Goals() []string {
	if sc.Goal == "" {
		return nil
	}
	return append([]string{sc.Goal}, sc.Joined...)
}

// Covers reports whether the run works on goal: a run of every goal covers all goals, a
// goal run covers its goal and the joined ones, and a task-limited run covers none.
func (sc Scope) Covers(goal string) bool {
	if sc.Task != "" {
		return false
	}
	if sc.Goal == "" {
		return true
	}
	return goal == sc.Goal || slices.Contains(sc.Joined, goal)
}

// content is the lock file body for sc held by pid.
func (sc Scope) content(pid int) string {
	content := strconv.Itoa(pid) + "\n"
	if sc.Goal != "" {
		content += "goal=" + sc.Goal + "\n"
	}
	if sc.Task != "" {
		content += "task=" + sc.Task + "\n"
	}
	content += "run=" + sc.RunID + "\n"
	for _, g := range sc.Joined {
		content += "joined=" + g + "\n"
	}
	return content
}

// Lock is a held run lock.
type Lock struct {
	f    *os.File
	path string
	sc   Scope
}

func setLock(f *os.File, typ int16) error {
	fl := syscall.Flock_t{Type: typ, Whence: 0, Start: 0, Len: 0}
	return syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &fl)
}

// Acquire takes the lock on path without blocking, creating the file, and records the
// current pid in it. When another process holds the lock the error names that process.
func Acquire(path string) (*Lock, error) {
	return AcquireScoped(path, Scope{})
}

// AcquireScoped is Acquire that also records the scope in the lock file: the pid on the
// first line, then `goal=<id>` and/or `task=<id>` lines, a `run=<id>` line and one
// `joined=<goal>` line per joined goal. The RunID is generated here as
// `<pid>-<unix nanos>`; any RunID in sc is ignored.
func AcquireScoped(path string, sc Scope) (*Lock, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve run lock path %s: %w", path, err)
	}
	abs = filepath.Clean(abs)
	heldMu.Lock()
	defer heldMu.Unlock()
	if _, ok := held[abs]; ok {
		return nil, fmt.Errorf("another mill run is active (pid %d, this process already holds run lock %s); wait for it to finish", os.Getpid(), abs)
	}
	f, err := os.OpenFile(abs, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open run lock %s: %w", abs, err)
	}
	if err := setLock(f, syscall.F_WRLCK); err != nil {
		// Contention means another process holds the lock, so reading the file here cannot
		// close a descriptor of a lock this process owns (the registry checked that above).
		holder := "unknown pid"
		if data, rerr := os.ReadFile(abs); rerr == nil {
			first, _, _ := strings.Cut(string(data), "\n")
			if s := strings.TrimSpace(first); s != "" {
				holder = "pid " + s
			}
		}
		f.Close()
		if err == syscall.EAGAIN || err == syscall.EACCES {
			return nil, fmt.Errorf("another mill run is active (%s, lock %s); wait for it to finish", holder, abs)
		}
		return nil, fmt.Errorf("lock %s: %w", abs, err)
	}
	if err := f.Truncate(0); err != nil {
		f.Close()
		return nil, fmt.Errorf("write pid to run lock %s: %w", abs, err)
	}
	sc.Joined = slices.Clone(sc.Joined)
	sc.RunID = strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if _, err := f.WriteAt([]byte(sc.content(os.Getpid())), 0); err != nil {
		f.Close()
		return nil, fmt.Errorf("write pid to run lock %s: %w", abs, err)
	}
	held[abs] = sc
	return &Lock{f: f, path: abs, sc: sc}, nil
}

// RunID returns the identifier AcquireScoped generated for this holder.
func (l *Lock) RunID() string {
	return l.sc.RunID
}

// Join adds goal to the run's joined goals and records it in the lock file; a goal the run
// already covers by name is a no-op. The file is rewritten through the open descriptor: the
// full content at offset 0, then a truncate to its length, so a concurrent Holder never
// reads an empty file and the fcntl lock is never dropped by a close.
func (l *Lock) Join(goal string) error {
	if l == nil || l.f == nil {
		return fmt.Errorf("join goal %s to run lock: the lock is not held; start a run first", goal)
	}
	heldMu.Lock()
	defer heldMu.Unlock()
	if goal == l.sc.Goal || slices.Contains(l.sc.Joined, goal) {
		return nil
	}
	sc := l.sc
	sc.Joined = append(slices.Clone(l.sc.Joined), goal)
	content := sc.content(os.Getpid())
	if _, err := l.f.WriteAt([]byte(content), 0); err != nil {
		return fmt.Errorf("write joined goal %s to run lock %s: %w", goal, l.path, err)
	}
	if err := l.f.Truncate(int64(len(content))); err != nil {
		return fmt.Errorf("truncate run lock %s after joining goal %s: %w", l.path, goal, err)
	}
	l.sc = sc
	held[l.path] = sc
	return nil
}

// Release unlocks, closes the lock file and forgets it in the registry.
func (l *Lock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	uerr := setLock(f, syscall.F_UNLCK)
	cerr := f.Close()
	heldMu.Lock()
	delete(held, l.path)
	heldMu.Unlock()
	if uerr != nil {
		return fmt.Errorf("unlock run lock: %w", uerr)
	}
	return cerr
}

// Held reports whether some process holds the lock on path, without taking it. When this
// process holds it, Held returns the current pid without opening the file, because closing
// a descriptor would drop the fcntl lock. Otherwise it asks the kernel with F_GETLK. A
// missing file means not held; any other failure is an error, never a guess.
func Held(path string) (pid int, isHeld bool, err error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return 0, false, fmt.Errorf("resolve run lock path %s: %w", path, err)
	}
	abs = filepath.Clean(abs)
	heldMu.Lock()
	defer heldMu.Unlock()
	if _, ok := held[abs]; ok {
		return os.Getpid(), true, nil
	}
	f, err := os.OpenFile(abs, os.O_RDONLY, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("open run lock %s: %w", abs, err)
	}
	defer f.Close()
	fl := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 0}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &fl); err != nil {
		return 0, false, fmt.Errorf("probe run lock %s: %w", abs, err)
	}
	if fl.Type == syscall.F_UNLCK {
		return 0, false, nil
	}
	return int(fl.Pid), true, nil
}

// Holder is Held that also returns the scope the holder recorded. When this process holds
// the lock the scope comes from the registry and the file is never opened. Otherwise the
// kernel is probed with F_GETLK and the scope is read from the file; an unreadable file is
// an error.
func Holder(path string) (pid int, sc Scope, isHeld bool, err error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return 0, Scope{}, false, fmt.Errorf("resolve run lock path %s: %w", path, err)
	}
	abs = filepath.Clean(abs)
	heldMu.Lock()
	defer heldMu.Unlock()
	if own, ok := held[abs]; ok {
		own.Joined = slices.Clone(own.Joined)
		return os.Getpid(), own, true, nil
	}
	f, err := os.OpenFile(abs, os.O_RDONLY, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, Scope{}, false, nil
		}
		return 0, Scope{}, false, fmt.Errorf("open run lock %s: %w", abs, err)
	}
	defer f.Close()
	fl := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 0}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &fl); err != nil {
		return 0, Scope{}, false, fmt.Errorf("probe run lock %s: %w", abs, err)
	}
	if fl.Type == syscall.F_UNLCK {
		return 0, Scope{}, false, nil
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return 0, Scope{}, false, fmt.Errorf("read run lock %s: %w", abs, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "goal="); ok {
			sc.Goal = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "task="); ok {
			sc.Task = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "run="); ok {
			sc.RunID = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "joined="); ok {
			if g := strings.TrimSpace(v); g != "" {
				sc.Joined = append(sc.Joined, g)
			}
		}
	}
	return int(fl.Pid), sc, true, nil
}
