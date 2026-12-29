//go:build unix

package host

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// reapHelperEnv turns the test binary into a sleep that lasts until it is killed: "sleep"
// sleeps, "ignore-term" ignores SIGTERM first. Once ready, its signal disposition included,
// it creates the file named in reapReadyEnv. macOS hides the
// environment of Apple platform binaries such as /bin/sleep from ps, so the tests run a
// copy of the test binary named sleep instead.
const (
	reapHelperEnv = "MILL_TEST_REAP_HELPER"
	reapReadyEnv  = "MILL_TEST_REAP_READY"
)

func init() {
	mode := os.Getenv(reapHelperEnv)
	if mode == "" {
		return
	}
	if mode == "ignore-term" {
		signal.Ignore(syscall.SIGTERM)
	}
	if err := os.WriteFile(os.Getenv(reapReadyEnv), nil, 0o644); err != nil {
		os.Stderr.WriteString("reap helper: " + err.Error() + "\n")
		os.Exit(127)
	}
	for {
		time.Sleep(time.Hour)
	}
}

// reapSleepBin returns a copy of the test binary named sleep.
func reapSleepBin(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "sleep")
	if os.Link(exe, bin) == nil {
		return bin
	}
	testenv.CopyExecutable(t, bin, exe)
	return bin
}

type reapProc struct {
	cmd  *exec.Cmd
	done chan struct{} // closed once the process has been waited for
}

func (p *reapProc) pid() int { return p.cmd.Process.Pid }

func (p *reapProc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// reapStart starts the sleep helper in a new process group with AttemptEnv=marker in its
// environment (none when marker is ""), and waits until it is ready. With ignoreTerm the
// process ignores SIGTERM and is started through sh -c 'trap "" TERM; exec ...'.
func reapStart(t *testing.T, bin, marker string, ignoreTerm bool) *reapProc {
	t.Helper()
	ready := filepath.Join(t.TempDir(), "ready")
	mode := "sleep"
	argv := append(testenv.PgrunArgv(), bin, sleepUntilKilled)
	if ignoreTerm {
		mode = "ignore-term"
		argv = append(testenv.PgrunArgv(), "/bin/sh", "-c", `trap "" TERM; exec "$0" "$1"`, bin, sleepUntilKilled)
	}
	env := []string{"PATH=" + os.Getenv("PATH"), reapHelperEnv + "=" + mode, reapReadyEnv + "=" + ready}
	if marker != "" {
		env = WithMarker(env, marker)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &reapProc{cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait() // the outcome is read from cmd.ProcessState
		close(p.done)
	}()
	t.Cleanup(func() {
		if !p.exited() {
			if err := syscall.Kill(-p.pid(), syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				t.Errorf("kill process group %d: %v", p.pid(), err)
			}
		}
		<-p.done
	})
	testenv.Eventually(t, "the sleep helper to be ready", func() bool {
		if _, err := os.Stat(ready); err == nil {
			return true
		}
		if p.exited() {
			t.Fatalf("sleep exited before it was ready: %v", cmd.ProcessState)
		}
		return false
	})
	return p
}

// reapWaitExit waits until p has exited and returns the signal that ended it.
func reapWaitExit(t *testing.T, p *reapProc) syscall.Signal {
	t.Helper()
	testenv.Receive(t, fmt.Sprintf("the exit of process %d", p.pid()), p.done)
	ws, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() {
		t.Fatalf("process %d exited with %v, want a signal", p.pid(), p.cmd.ProcessState)
	}
	return ws.Signal()
}

func TestReapMarkedKillsOnlyProcessesWithTheExactMarker(t *testing.T) {
	t.Parallel()
	bin := reapSleepBin(t)
	m := NewMarker("test", "reap")
	target := reapStart(t, bin, m, false)
	others := map[string]*reapProc{
		"different marker": reapStart(t, bin, NewMarker("test", "reap"), false),
		"marker prefix":    reapStart(t, bin, m+"0", false),
		"extended marker":  reapStart(t, bin, m+"/child", false),
		"no marker":        reapStart(t, bin, "", false),
	}

	// A grace no machine reaches: the process ends on SIGTERM however slowly it runs.
	found, err := ReapMarked(m, testenv.HangLimit(t), 5*time.Millisecond)
	if err != nil {
		t.Fatalf("ReapMarked: %v", err)
	}
	if want := []Leftover{{PID: target.pid(), Command: "sleep", Found: "marker"}}; !slices.Equal(found, want) {
		t.Fatalf("found %v, want %v", found, want)
	}
	if sig := reapWaitExit(t, target); sig != syscall.SIGTERM {
		t.Fatalf("marked process ended by %v, want SIGTERM", sig)
	}
	for name, p := range others {
		if p.exited() {
			t.Errorf("%s: process %d was stopped: %v", name, p.pid(), p.cmd.ProcessState)
		} else if err := syscall.Kill(p.pid(), 0); err != nil {
			t.Errorf("%s: process %d is gone: %v", name, p.pid(), err)
		}
	}
}

// rclkFake is a fake clock for the reap grace: sleep advances now by d and adds d to slept.
// Before each sleep it records whether p had already ended, so a SIGKILL sent before the
// grace is seen. It yields so the real process can be polled.
type rclkFake struct {
	p          *reapProc
	now        time.Time
	slept      time.Duration
	endedEarly time.Duration // slept when p was first seen ended during the grace, or -1
}

func rclkNewFake(p *reapProc) *rclkFake {
	return &rclkFake{p: p, now: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), endedEarly: -1}
}

func (c *rclkFake) clock() rclkClock {
	return rclkClock{
		now: func() time.Time { return c.now },
		sleep: func(d time.Duration) {
			if c.endedEarly < 0 && c.p.exited() {
				c.endedEarly = c.slept
			}
			c.now = c.now.Add(d)
			c.slept += d
			runtime.Gosched()
		},
	}
}

// rclkCheckKilledAfterGrace fails t unless p stayed alive while the fake clock waited out
// grace, the clock advanced by at least grace before the reap returned, and p ended by
// SIGKILL.
func rclkCheckKilledAfterGrace(t *testing.T, c *rclkFake, p *reapProc, grace time.Duration) {
	t.Helper()
	if c.endedEarly >= 0 {
		t.Fatalf("process ended after %v of the grace of %v on the fake clock, want it alive until SIGKILL", c.endedEarly, grace)
	}
	if c.slept < grace {
		t.Fatalf("reap slept %v on the fake clock before SIGKILL, want at least the grace of %v", c.slept, grace)
	}
	if sig := reapWaitExit(t, p); sig != syscall.SIGKILL {
		t.Fatalf("process ended by %v, want SIGKILL", sig)
	}
}

func TestReapMarkedKillsAProcessThatIgnoresTermAfterGrace(t *testing.T) {
	t.Parallel()
	bin := reapSleepBin(t)
	m := NewMarker("test", "reap-ignore-term")
	p := reapStart(t, bin, m, true)

	const grace = 200 * time.Millisecond
	clk := rclkNewFake(p)
	found, err := rclkReapMarked(m, grace, 5*time.Millisecond, clk.clock())
	if err != nil {
		t.Fatalf("ReapMarked: %v", err)
	}
	if want := []Leftover{{PID: p.pid(), Command: "sleep", Found: "marker"}}; !slices.Equal(found, want) {
		t.Fatalf("found %v, want %v", found, want)
	}
	rclkCheckKilledAfterGrace(t, clk, p, grace)
}

func TestReapMarkedWithNoProcessesFindsNone(t *testing.T) {
	t.Parallel()
	found, err := ReapMarked(NewMarker("test", "nobody"), time.Second, 5*time.Millisecond)
	if err != nil || len(found) != 0 {
		t.Fatalf("ReapMarked = %v, %v, want no processes and no error", found, err)
	}
}

func TestReapMarkedRejectsAnEmptyMarker(t *testing.T) {
	t.Parallel()
	if found, err := ReapMarked("", time.Second, 5*time.Millisecond); err == nil {
		t.Fatalf("ReapMarked(\"\") = %v, nil, want an error", found)
	}
}

func TestMarkedProcessesFailsWhenTheSourceCannotBeRead(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	script := func(name, body string) string {
		p := filepath.Join(dir, name)
		testenv.WriteExecutable(t, p, []byte("#!/bin/sh\n"+body+"\n"))
		return p
	}
	var cases map[string]string
	switch runtime.GOOS {
	case "darwin":
		cases = map[string]string{
			"ps fails":             script("ps-fails", "echo 'ps: broken' >&2; exit 1"),
			"ps prints garbage":    script("ps-garbage", "echo 'not a process list'"),
			"ps is missing":        filepath.Join(dir, "no-such-ps"),
			"names ps fails":       script("ps-names-fails", `case "$1" in -E) echo "1 x MILL_ATTEMPT=m";; *) exit 1;; esac`),
			"names ps has garbage": script("ps-names-garbage", `case "$1" in -E) echo "1 x MILL_ATTEMPT=m";; *) echo "x";; esac`),
		}
	case "linux":
		cases = map[string]string{"no proc file system": filepath.Join(dir, "no-proc")}
	default:
		cases = map[string]string{"platform cannot read environments": ""}
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			if ls, err := markedProcessesFrom(src, "m"); err == nil {
				t.Fatalf("markedProcessesFrom = %v, nil, want an error", ls)
			}
		})
	}
}

func TestNewMarkerJoinsPartsAndAddsRandomSuffix(t *testing.T) {
	t.Parallel()
	a, b := NewMarker("g1", "task", "a1"), NewMarker("g1", "task", "a1")
	if a == b {
		t.Fatalf("two markers for the same parts are both %q", a)
	}
	for _, m := range []string{a, b} {
		suffix, ok := strings.CutPrefix(m, "g1/task/a1/")
		if !ok || len(suffix) != 16 || strings.Trim(suffix, "0123456789abcdef") != "" {
			t.Fatalf("marker %q, want g1/task/a1/ and 16 hex digits", m)
		}
	}
}

func TestWithMarkerReplacesExistingEntryWithoutChangingInput(t *testing.T) {
	t.Parallel()
	env := []string{"A=1", AttemptEnv + "=old", "B=2", AttemptEnv + "=older", AttemptEnv + "X=keep"}
	orig := slices.Clone(env)
	got := WithMarker(env, "new")
	want := []string{"A=1", "B=2", AttemptEnv + "X=keep", AttemptEnv + "=new"}
	if !slices.Equal(got, want) {
		t.Fatalf("WithMarker = %q, want %q", got, want)
	}
	if !slices.Equal(env, orig) {
		t.Fatalf("WithMarker changed its input to %q, want %q", env, orig)
	}
	if got := WithMarker(nil, "m"); !slices.Equal(got, []string{AttemptEnv + "=m"}) {
		t.Fatalf("WithMarker(nil) = %q", got)
	}
}

func TestFormatLeftoversSortsAndDeduplicatesNames(t *testing.T) {
	t.Parallel()
	got := FormatLeftovers([]Leftover{{PID: 1, Command: "sleep"}, {PID: 2, Command: "node"}, {PID: 3, Command: "sleep"}, {PID: 4, Command: "bash"}})
	if want := "bash, node, sleep"; got != want {
		t.Fatalf("FormatLeftovers = %q, want %q", got, want)
	}
	if got := FormatLeftovers(nil); got != "" {
		t.Fatalf("FormatLeftovers(nil) = %q, want empty", got)
	}
}
