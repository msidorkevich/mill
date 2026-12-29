//go:build unix

package host

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// AttemptEnv is the environment variable that marks every process started for one attempt,
// so its leftovers can be found after the worker exits.
const AttemptEnv = "MILL_ATTEMPT"

// Production defaults for ReapMarked.
const (
	ReapGrace = 2 * time.Second       // how long processes get to exit after SIGTERM
	ReapPoll  = 50 * time.Millisecond // how often they are checked meanwhile
)

// Leftover is a live process left behind by an attempt.
type Leftover struct {
	PID     int
	Command string // base name of the executable
	Found   string // how it was found: "marker" (ReapMarked, ReapAttemptGroups) or "parent" (a child of a marked process, ReapAttemptGroups)
}

// NewMarker returns the parts joined with "/" followed by "/" and 8 random bytes in hex, so
// two markers for the same parts differ.
func NewMarker(parts ...string) string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("attempt marker: read random bytes: %v", err)) // never fails since Go 1.24
	}
	return strings.Join(parts, "/") + "/" + hex.EncodeToString(b)
}

// WithMarker returns a copy of env without any AttemptEnv entry and with
// AttemptEnv=marker appended. env itself is never modified.
func WithMarker(env []string, marker string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, AttemptEnv+"=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, AttemptEnv+"="+marker)
}

// FormatLeftovers returns the sorted, de-duplicated command names of ls joined with ", ".
func FormatLeftovers(ls []Leftover) string {
	names := make([]string, 0, len(ls))
	for _, l := range ls {
		names = append(names, l.Command)
	}
	slices.Sort(names)
	return strings.Join(slices.Compact(names), ", ")
}

// MergeLeftovers returns marker followed by the entries of group whose pid is not in marker.
func MergeLeftovers(marker, group []Leftover) []Leftover {
	out := slices.Clone(marker)
	for _, g := range group {
		if !slices.ContainsFunc(marker, func(m Leftover) bool { return m.PID == g.PID }) {
			out = append(out, g)
		}
	}
	return out
}

// ReapMarked stops every live process of the current user whose environment holds
// AttemptEnv=marker: each gets SIGTERM, the rest get SIGKILL once none is left or grace has
// passed, checked every poll. It returns the processes found at the start, with Found
// "marker".
func ReapMarked(marker string, grace, poll time.Duration) ([]Leftover, error) {
	return rclkReapMarked(marker, grace, poll, rclkReal)
}

// rclkClock is the clock the reap grace is waited out on: now reads the time and sleep waits
// for d.
type rclkClock struct {
	now   func() time.Time
	sleep func(d time.Duration)
}

// rclkReal is the wall clock the exported reap functions use.
var rclkReal = rclkClock{now: time.Now, sleep: time.Sleep}

// rclkReapMarked is ReapMarked waiting out the grace on clk.
func rclkReapMarked(marker string, grace, poll time.Duration, clk rclkClock) ([]Leftover, error) {
	if marker == "" {
		return nil, errors.New("reap leftover processes: empty attempt marker")
	}
	found, err := MarkedProcesses(marker)
	if err != nil {
		return nil, fmt.Errorf("reap leftover processes: %w", err)
	}
	for i := range found {
		found[i].Found = "marker"
	}
	if err := reapFound(found, func() ([]Leftover, error) { return MarkedProcesses(marker) }, grace, poll, clk); err != nil {
		return found, fmt.Errorf("reap leftover processes of attempt %s: %w: stop them by hand with kill", marker, err)
	}
	return found, nil
}

// ReapMarkedExcept is ReapMarked, except that the processes spare reports true for are left
// running: it returns the processes it stopped and, apart, those it spared, both with Found
// "marker". A nil spare spares nothing.
func ReapMarkedExcept(marker string, spare func(Leftover) bool, grace, poll time.Duration) (found, spared []Leftover, err error) {
	if marker == "" {
		return nil, nil, errors.New("reap leftover processes: empty attempt marker")
	}
	all, err := MarkedProcesses(marker)
	if err != nil {
		return nil, nil, fmt.Errorf("reap leftover processes: %w", err)
	}
	found = []Leftover{}
	for _, l := range all {
		l.Found = "marker"
		if spare != nil && spare(l) {
			spared = append(spared, l)
		} else {
			found = append(found, l)
		}
	}
	list := func() ([]Leftover, error) {
		now, err := MarkedProcesses(marker)
		return slices.DeleteFunc(now, func(l Leftover) bool {
			return slices.ContainsFunc(spared, func(s Leftover) bool { return s.PID == l.PID })
		}), err
	}
	if err := reapFound(found, list, grace, poll, rclkReal); err != nil {
		return found, spared, fmt.Errorf("reap leftover processes of attempt %s: %w: stop them by hand with kill", marker, err)
	}
	return found, spared, nil
}

// CommandLine returns the command line of process pid with its arguments, as ps shows it.
func CommandLine(pid int) (string, error) {
	out, err := exec.Command("ps", "-ww", "-o", "args=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return "", fmt.Errorf("read the command line of process %d with ps: %w", pid, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// reapFound sends SIGTERM to every process in found, then SIGKILL to those that list still
// returns once grace has passed on clk, checked every poll. It returns the joined failures.
func reapFound(found []Leftover, list func() ([]Leftover, error), grace, poll time.Duration, clk rclkClock) error {
	if len(found) == 0 {
		return nil
	}
	var errs []error
	signal := func(pid int, sig syscall.Signal) {
		if err := syscall.Kill(pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			errs = append(errs, fmt.Errorf("send %v to leftover process %d: %w", sig, pid, err))
		}
	}
	for _, l := range found {
		signal(l.PID, syscall.SIGTERM)
	}
	alive := pidsOf(found)
	deadline := clk.now().Add(grace)
	for len(alive) > 0 && clk.now().Before(deadline) {
		clk.sleep(min(poll, deadline.Sub(clk.now())))
		now, err := list()
		if err != nil {
			// Unable to tell who is left, so every process found at the start gets SIGKILL.
			errs = append(errs, fmt.Errorf("check leftover processes: %w", err))
			alive = pidsOf(found)
			break
		}
		alive = slices.DeleteFunc(alive, func(pid int) bool {
			return !slices.ContainsFunc(now, func(l Leftover) bool { return l.PID == pid })
		})
	}
	for _, pid := range alive {
		signal(pid, syscall.SIGKILL)
	}
	return errors.Join(errs...)
}

func pidsOf(ls []Leftover) []int {
	pids := make([]int, len(ls))
	for i, l := range ls {
		pids[i] = l.PID
	}
	return pids
}

// hasMarker reports whether the environment entries hold exactly AttemptEnv=marker.
func hasMarker(entries []string, marker string) bool {
	return slices.Contains(entries, AttemptEnv+"="+marker)
}
