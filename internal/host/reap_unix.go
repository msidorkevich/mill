//go:build unix

package host

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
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

// Leftover is a live process that still carries an attempt marker.
type Leftover struct {
	PID     int
	Command string // base name of the executable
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

// ReapMarked stops every live process of the current user whose environment holds
// AttemptEnv=marker: each gets SIGTERM, the rest get SIGKILL once none is left or grace has
// passed, checked every poll. It returns the processes found at the start.
func ReapMarked(marker string, grace, poll time.Duration) ([]Leftover, error) {
	if marker == "" {
		return nil, errors.New("reap leftover processes: empty attempt marker")
	}
	found, err := MarkedProcesses(marker)
	if err != nil {
		return nil, fmt.Errorf("reap leftover processes: %w", err)
	}
	if len(found) == 0 {
		return found, nil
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
	deadline := time.Now().Add(grace)
	for len(alive) > 0 && time.Now().Before(deadline) {
		time.Sleep(min(poll, time.Until(deadline)))
		now, err := MarkedProcesses(marker)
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
	if len(errs) > 0 {
		return found, fmt.Errorf("reap leftover processes of attempt %s: %w: stop them by hand with kill", marker, errors.Join(errs...))
	}
	return found, nil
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
