//go:build unix

package gate

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/testenv"
)

// grReadyEnv turns the test binary into `sleep 300`: it creates the file named in the
// variable, then sleeps. macOS hides the environment of Apple platform binaries such as
// /bin/sleep, so the tests run a copy of the test binary named sleep instead.
const grReadyEnv = "MILL_TEST_GR_READY"

func init() {
	ready := os.Getenv(grReadyEnv)
	if ready == "" {
		return
	}
	if err := os.WriteFile(ready, nil, 0o644); err != nil {
		os.Stderr.WriteString("gr helper: " + err.Error() + "\n")
		os.Exit(127)
	}
	time.Sleep(300 * time.Second)
	os.Exit(0)
}

// grSleepBin returns a copy of the test binary named sleep.
func grSleepBin(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	b, err := io.ReadAll(src)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "sleep")
	testenv.WriteExecutable(t, bin, b)
	return bin
}

// grLeave returns a script that leaves `sleep 300` running in its own process group with
// its output redirected, and waits until it runs. Its pid is written to <dir>/pid.
func grLeave(bin, dir string) string {
	ready := filepath.Join(dir, "ready")
	return grReadyEnv + "=" + testenv.Quote(ready) + " " + testenv.PgrunPrefix() + " " +
		testenv.Quote(bin) + " 300 >/dev/null 2>&1 &\n" +
		"echo $! > " + testenv.Quote(filepath.Join(dir, "pid")) + "\n" +
		testenv.WaitForFileScript(dir, "ready")
}

// grPid reads the pid grLeave recorded and kills that process group when the test ends, in
// case the gate did not.
func grPid(t *testing.T, dir string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		t.Fatalf("pid file holds %q", b)
	}
	t.Cleanup(func() {
		if grAlive(pid) {
			if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				t.Errorf("kill process group %d: %v", pid, err)
			}
		}
	})
	return pid
}

func grAlive(pid int) bool { return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

// grWaitGone waits for an orphaned process to be collected after it was killed.
func grWaitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for grAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("leftover process %d is still alive", pid)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func grOpts(t *testing.T, cmds ...string) Options {
	o := opts(t, cmds...)
	o.ReapGrace, o.ReapPoll = 5*time.Second, 5*time.Millisecond
	return o
}

func grLog(t *testing.T, c CmdResult) string {
	t.Helper()
	b, err := os.ReadFile(c.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const grLine = "mill: killed 1 leftover process(es) started by the gate command: sleep\n"

func TestGateReapsLeftoverProcessAndSparesOthers(t *testing.T) {
	t.Parallel()
	bin, dir := grSleepBin(t), t.TempDir()

	ready := filepath.Join(t.TempDir(), "ready")
	other := exec.Command(bin, "300")
	other.Env = []string{grReadyEnv + "=" + ready}
	if err := testenv.StartRetry(other); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = other.Wait() // only whether it ended matters
		close(done)
	}()
	t.Cleanup(func() {
		if err := other.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("kill unrelated process: %v", err)
		}
		<-done
	})

	o := grOpts(t, "printf 'no newline'\n"+grLeave(bin, dir))
	o.Label = "g1/task a1 gate" // real labels hold spaces
	r := Run(context.Background(), o)
	pid := grPid(t, dir)
	c := r.Commands[0]
	if !r.Passed || c.Exit != 0 || c.Note != "" {
		t.Fatalf("result = %+v", r)
	}
	grWaitGone(t, pid)
	select {
	case <-done:
		t.Fatalf("the unrelated process was stopped: %v", other.ProcessState)
	default:
	}
	if !slices.Equal(c.Leftover, []string{"sleep"}) {
		t.Fatalf("leftover = %q, want [sleep]", c.Leftover)
	}
	if got, want := grLog(t, c), "no newline\n"+grLine; got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
	if c.Tail != "no newline" {
		t.Fatalf("tail = %q, want only the command's output", c.Tail)
	}
}

// grLineFor is the log line the gate writes for the named leftovers.
func grLineFor(names []string) string {
	return "mill: killed " + strconv.Itoa(len(names)) + " leftover process(es) started by the gate command: " +
		strings.Join(names, ", ") + "\n"
}

// grLeftoverIsOurs reports whether the leftovers are the sleeper plus, at most, the commands
// that testenv.WaitForFileScript's loop runs: `date` for its deadline and `sleep` for its poll.
// The reaper can catch those while the loop is live, so only the sleeper must be present.
func grLeftoverIsOurs(leftover []string) bool {
	if !slices.Contains(leftover, "sleep") {
		return false
	}
	for _, name := range leftover {
		if name != "sleep" && name != "date" {
			return false
		}
	}
	return true
}

func TestGateReapsAfterEveryOutcome(t *testing.T) {
	t.Parallel()
	bin := grSleepBin(t)
	for name, end := range map[string]string{"fail": "exit 3", "timeout": "wait", "interrupt": "wait"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			script := grLeave(bin, dir) + "\n"
			if end == "wait" {
				// A foreground wait that ends with the test's directory at the latest.
				script += ": > " + testenv.Quote(filepath.Join(dir, "waiting")) + "\n" +
					testenv.WaitForFileScript(dir, "never")
			} else {
				script += end
			}
			o := grOpts(t, script)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch name {
			case "timeout":
				o.Timeout = 5 * time.Second
			case "interrupt":
				go func() {
					for ctx.Err() == nil {
						if _, err := os.Stat(filepath.Join(dir, "waiting")); err == nil {
							cancel()
						}
						time.Sleep(5 * time.Millisecond)
					}
				}()
			}
			r := Run(ctx, o)
			pid := grPid(t, dir)
			c := r.Commands[0]
			want := map[string]string{"fail": "", "timeout": "timed out after 5s", "interrupt": "interrupted"}[name]
			if r.Passed || c.Error != want {
				t.Fatalf("command = %+v, want error %q", c, want)
			}
			grWaitGone(t, pid)
			if !grLeftoverIsOurs(c.Leftover) || !strings.HasSuffix(grLog(t, c), grLineFor(c.Leftover)) {
				t.Fatalf("leftover = %q, log = %q", c.Leftover, grLog(t, c))
			}
		})
	}
}

func TestGateReapsWithAMarkerPerCommandAndLeavesCleanLogsAlone(t *testing.T) {
	t.Parallel()
	o := opts(t, `echo "$MILL_ATTEMPT"`, `echo "$MILL_ATTEMPT"`)
	o.Label = "lbl"
	var reaped []string
	o.reap = func(marker string, grace, poll time.Duration) ([]host.Leftover, error) {
		if grace != host.ReapGrace || poll != host.ReapPoll {
			t.Errorf("grace, poll = %v, %v, want the defaults", grace, poll)
		}
		reaped = append(reaped, marker)
		return host.ReapMarked(marker, grace, poll)
	}
	r := Run(context.Background(), o)
	if !r.Passed || len(reaped) != 2 {
		t.Fatalf("result = %+v, reaped %q", r, reaped)
	}
	for i, c := range r.Commands {
		re := regexp.MustCompile(`^gate/lbl/` + strconv.Itoa(i+1) + `/[0-9a-f]{16}$`)
		if !re.MatchString(c.Tail) || c.Tail != reaped[i] {
			t.Errorf("command %d saw marker %q and %q was reaped", i+1, c.Tail, reaped[i])
		}
		if got := grLog(t, c); got != c.Tail+"\n" || c.Leftover != nil || c.Note != "" {
			t.Errorf("command %d: log = %q, result = %+v", i+1, got, c)
		}
	}
}

func TestGateReapsFailureIsNotedWithoutFailingTheCommand(t *testing.T) {
	t.Parallel()
	o := opts(t, "echo ok")
	o.reap = func(string, time.Duration, time.Duration) ([]host.Leftover, error) {
		return []host.Leftover{{PID: 1, Command: "sleep"}}, errors.New("ps broke")
	}
	r := Run(context.Background(), o)
	c := r.Commands[0]
	if !r.Passed || c.Note != "could not check for leftover processes: ps broke" {
		t.Fatalf("result = %+v", r)
	}
	if c.Leftover != nil || grLog(t, c) != "ok\n" {
		t.Fatalf("reported killed processes: leftover = %q, log = %q", c.Leftover, grLog(t, c))
	}
}

func TestGateReapsAfterAStartFailureAndAppendsToTheNote(t *testing.T) {
	t.Parallel()
	h, _ := stuckHerdr(t)
	missing := host.NewExec()
	o := opts(t, "true")
	o.Host, o.Fallback, o.Dir = h, missing, filepath.Join(o.Dir, "missing")
	calls := 0
	o.reap = func(string, time.Duration, time.Duration) ([]host.Leftover, error) {
		calls++
		return nil, errors.New("ps broke")
	}
	c := Run(context.Background(), o).Commands[0]
	if !c.StartFailed || calls != 1 {
		t.Fatalf("command = %+v, reap calls = %d", c, calls)
	}
	if !strings.HasPrefix(c.Note, "herdr could not start it") || !strings.HasSuffix(c.Note, "; could not check for leftover processes: ps broke") {
		t.Fatalf("note = %q", c.Note)
	}
}
