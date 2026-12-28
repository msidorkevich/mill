//go:build unix

package host

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// errProcGone reports that the process no longer exists.
var errProcGone = errors.New("process is gone")

// procState returns the state letters and the parent pid of a process: on
// Linux from /proc/<pid>/stat, elsewhere from `ps -o stat=,ppid= -p <pid>`.
// A state starting with Z is a zombie. It returns errProcGone when the process
// does not exist and any other error when the state cannot be read.
func procState(pid int) (state string, ppid int, err error) {
	if runtime.GOOS == "linux" {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if errors.Is(err, os.ErrNotExist) {
			return "", 0, errProcGone
		}
		if err != nil {
			return "", 0, fmt.Errorf("read state of process %d: %w", pid, err)
		}
		// The command name is in parentheses and may contain spaces or ')'.
		s := string(b)
		i := strings.LastIndexByte(s, ')')
		if i < 0 {
			return "", 0, fmt.Errorf("unexpected /proc/%d/stat %q", pid, s)
		}
		f := strings.Fields(s[i+1:])
		if len(f) < 2 {
			return "", 0, fmt.Errorf("unexpected /proc/%d/stat %q", pid, s)
		}
		pp, err := strconv.Atoi(f[1])
		if err != nil {
			return "", 0, fmt.Errorf("parent pid in /proc/%d/stat %q: %w", pid, s, err)
		}
		return f[0], pp, nil
	}
	out, err := exec.Command("ps", "-o", "stat=,ppid=", "-p", strconv.Itoa(pid)).Output()
	f := strings.Fields(string(out))
	if len(f) == 0 {
		var ee *exec.ExitError
		if err == nil || errors.As(err, &ee) {
			// ps exits 1 with no output when the pid does not exist.
			return "", 0, errProcGone
		}
		return "", 0, fmt.Errorf("run ps for process %d: %w", pid, err)
	}
	if len(f) < 2 {
		return "", 0, fmt.Errorf("unexpected ps output %q for process %d", out, pid)
	}
	pp, err := strconv.Atoi(f[1])
	if err != nil {
		return "", 0, fmt.Errorf("parent pid in ps output %q: %w", out, err)
	}
	return f[0], pp, nil
}

func TestProcStateDetectsZombie(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := false
	defer func() {
		if !reaped {
			cmd.Wait()
		}
	}()
	pid := cmd.Process.Pid
	var lastErr error
	var lastState string
	var ppid int
	testenv.Eventually(t, fmt.Sprintf("process %d to be a zombie", pid), func() bool {
		lastState, ppid, lastErr = procState(pid)
		if lastErr != nil {
			t.Fatalf("procState(%d): %v", pid, lastErr)
		}
		return strings.HasPrefix(lastState, "Z")
	})
	if ppid != os.Getpid() {
		t.Fatalf("zombie %d has parent %d, want %d", pid, ppid, os.Getpid())
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	reaped = true
	if _, _, err := procState(pid); !errors.Is(err, errProcGone) {
		t.Fatalf("procState after reaping = %v, want errProcGone", err)
	}
}
