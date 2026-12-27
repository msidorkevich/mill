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
// order. RunID identifies the holder; AcquireScoped sets it. Started is when the lock was
// taken (whole seconds, UTC) and Log is the path of the run's log file, empty when unknown.
type Scope struct {
	Goal, Task string
	Joined     []string
	RunID      string
	Started    time.Time
	Log        string
	// Stale is why the run was marked stale, empty when it was not.
	Stale string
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
	if !sc.Started.IsZero() {
		content += "started=" + sc.Started.UTC().Format(time.RFC3339) + "\n"
	}
	if sc.Log != "" {
		content += "log=" + sc.Log + "\n"
	}
	for _, g := range sc.Joined {
		content += "joined=" + g + "\n"
	}
	if sc.Stale != "" {
		content += "stale=" + sc.Stale + "\n"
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
// first line, then `goal=<id>` and/or `task=<id>` lines, a `run=<id>` line, a
// `started=<RFC 3339 UTC>` line, a `log=<path>` line when sc.Log is set and one
// `joined=<goal>` line per joined goal. The RunID is generated here as
// `<pid>-<unix nanos>`; any RunID in sc is ignored. Started defaults to now when sc leaves it
// zero and is kept to whole seconds in UTC, as the file records it.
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
	now := time.Now()
	sc.RunID = strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(now.UnixNano(), 10)
	if sc.Started.IsZero() {
		sc.Started = now
	}
	sc.Started = sc.Started.UTC().Truncate(time.Second)
	if _, err := f.WriteAt([]byte(sc.content(os.Getpid())), 0); err != nil {
		f.Close()
		return nil, fmt.Errorf("write pid to run lock %s: %w", abs, err)
	}
	held[abs] = sc
	return &Lock{f: f, path: abs, sc: sc}, nil
}

// RunID returns the identifier AcquireScoped generated for this holder.
func (l *Lock) RunID() string {
	heldMu.Lock()
	defer heldMu.Unlock()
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

// MarkStale records reason in the lock file as a `stale=<reason>` line (newlines become
// spaces); a second call replaces the reason. The file is rewritten through the open
// descriptor like Join does, so the fcntl lock is never dropped.
func (l *Lock) MarkStale(reason string) error {
	if l == nil || l.f == nil {
		return fmt.Errorf("mark run stale: the lock is not held; start a run first")
	}
	heldMu.Lock()
	defer heldMu.Unlock()
	reason = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(reason)
	sc := l.sc
	sc.Stale = reason
	content := sc.content(os.Getpid())
	if _, err := l.f.WriteAt([]byte(content), 0); err != nil {
		return fmt.Errorf("write stale mark to run lock %s: %w", l.path, err)
	}
	if err := l.f.Truncate(int64(len(content))); err != nil {
		return fmt.Errorf("truncate run lock %s after marking it stale: %w", l.path, err)
	}
	l.sc = sc
	held[l.path] = sc
	return nil
}

// Release empties the lock file through the open descriptor, unlocks, closes it and forgets
// it in the registry. A cleanly ended run leaves an empty file, which Dead tells apart from
// the content a killed holder leaves behind.
func (l *Lock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	terr := f.Truncate(0)
	uerr := setLock(f, syscall.F_UNLCK)
	cerr := f.Close()
	heldMu.Lock()
	delete(held, l.path)
	heldMu.Unlock()
	if terr != nil {
		return fmt.Errorf("empty run lock %s on release: %w; remove the file by hand once no mill run is active", l.path, terr)
	}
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
	sc, err = parseScope(string(data))
	if err != nil {
		return 0, Scope{}, false, fmt.Errorf("read run lock %s: %w", abs, err)
	}
	return int(fl.Pid), sc, true, nil
}

// parseScope reads the scope lines of a lock file body.
func parseScope(data string) (Scope, error) {
	var sc Scope
	for _, line := range strings.Split(data, "\n") {
		if v, ok := strings.CutPrefix(line, "goal="); ok {
			sc.Goal = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "task="); ok {
			sc.Task = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "run="); ok {
			sc.RunID = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "started="); ok {
			t, err := time.Parse(time.RFC3339, strings.TrimSpace(v))
			if err != nil {
				return Scope{}, fmt.Errorf("bad started line %q: %w", line, err)
			}
			sc.Started = t.UTC()
		} else if v, ok := strings.CutPrefix(line, "log="); ok {
			sc.Log = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "stale="); ok {
			sc.Stale = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "joined="); ok {
			if g := strings.TrimSpace(v); g != "" {
				sc.Joined = append(sc.Joined, g)
			}
		}
	}
	return sc, nil
}

// DeadRun is what a lock file left behind by a holder that ended without Release records:
// the holder's pid, its scope and when the file was last written.
type DeadRun struct {
	PID       int
	Scope     Scope
	LastWrite time.Time
}

// Dead reports a run that ended without releasing its lock: the file at path has content but
// no process holds the lock. It is false when the file is missing or empty, when another
// process holds the lock (asked with F_GETLK) and when this process holds it (the registry,
// so the file is never opened and the lock never dropped). An unreadable or malformed file is
// an error, never a guess.
func Dead(path string) (DeadRun, bool, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return DeadRun{}, false, fmt.Errorf("resolve run lock path %s: %w", path, err)
	}
	abs = filepath.Clean(abs)
	heldMu.Lock()
	defer heldMu.Unlock()
	if _, ok := held[abs]; ok {
		return DeadRun{}, false, nil
	}
	f, err := os.OpenFile(abs, os.O_RDONLY, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return DeadRun{}, false, nil
		}
		return DeadRun{}, false, fmt.Errorf("open run lock %s: %w", abs, err)
	}
	defer f.Close()
	fl := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 0}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &fl); err != nil {
		return DeadRun{}, false, fmt.Errorf("probe run lock %s: %w", abs, err)
	}
	if fl.Type != syscall.F_UNLCK {
		return DeadRun{}, false, nil
	}
	info, err := f.Stat()
	if err != nil {
		return DeadRun{}, false, fmt.Errorf("stat run lock %s: %w", abs, err)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return DeadRun{}, false, fmt.Errorf("read run lock %s: %w", abs, err)
	}
	if strings.TrimSpace(string(data)) == "" {
		return DeadRun{}, false, nil
	}
	first, _, _ := strings.Cut(string(data), "\n")
	pid, err := strconv.Atoi(strings.TrimSpace(first))
	if err != nil {
		return DeadRun{}, false, fmt.Errorf("read run lock %s: first line %q is not a pid; remove the file once no mill run is active", abs, first)
	}
	sc, err := parseScope(string(data))
	if err != nil {
		return DeadRun{}, false, fmt.Errorf("read run lock %s: %w; remove the file once no mill run is active", abs, err)
	}
	return DeadRun{PID: pid, Scope: sc, LastWrite: info.ModTime()}, true, nil
}
