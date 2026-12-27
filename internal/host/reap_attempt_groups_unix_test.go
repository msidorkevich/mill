//go:build unix

package host

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// ragHelperEnv turns the test binary into a process that lives until it is killed: "sleep"
// only sleeps, "spawn" first starts /bin/sleep as its child. Once ready it writes the pid of
// that child ("spawn") or nothing ("sleep") to the file named in ragReadyEnv.
const (
	ragHelperEnv = "MILL_TEST_RAG_HELPER"
	ragReadyEnv  = "MILL_TEST_RAG_READY"
)

func init() {
	mode := os.Getenv(ragHelperEnv)
	if mode == "" {
		return
	}
	ready := os.Getenv(ragReadyEnv)
	data := ""
	if mode == "spawn" {
		cmd := exec.Command("/bin/sleep", sleepUntilKilled)
		if err := cmd.Start(); err != nil {
			os.Stderr.WriteString("rag helper: " + err.Error() + "\n")
			os.Exit(127)
		}
		data = strconv.Itoa(cmd.Process.Pid)
	}
	if err := os.WriteFile(ready+".tmp", []byte(data), 0o644); err != nil {
		os.Stderr.WriteString("rag helper: " + err.Error() + "\n")
		os.Exit(127)
	}
	if err := os.Rename(ready+".tmp", ready); err != nil {
		os.Stderr.WriteString("rag helper: " + err.Error() + "\n")
		os.Exit(127)
	}
	for {
		time.Sleep(time.Hour)
	}
}

// ragSkipUnsupported skips the test where mill cannot list process groups.
func ragSkipUnsupported(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skipf("mill cannot list process groups on %s", runtime.GOOS)
	}
}

type ragProc struct {
	cmd   *exec.Cmd
	done  chan struct{} // closed once the process has been waited for
	child int           // pid of the /bin/sleep child in mode "spawn"
}

func (p *ragProc) pid() int { return p.cmd.Process.Pid }

func (p *ragProc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// ragStart starts the helper in mode in a new process group (Setpgid), with
// AttemptEnv=marker in its environment unless marker is "", and waits until it is ready.
// The whole group is killed when the test ends.
func ragStart(t *testing.T, mode, marker string) *ragProc {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(t.TempDir(), "ready")
	env := []string{"PATH=" + os.Getenv("PATH"), ragHelperEnv + "=" + mode, ragReadyEnv + "=" + ready}
	if marker != "" {
		env = WithMarker(env, marker)
	}
	cmd := exec.Command(exe, "-test.run=^$")
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &ragProc{cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait() // the outcome is read from cmd.ProcessState
		close(p.done)
	}()
	t.Cleanup(func() {
		if err := syscall.Kill(-p.pid(), syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("kill process group %d: %v", p.pid(), err)
		}
		<-p.done
		if p.child > 0 {
			ragWaitGone(t, p.child)
		}
	})
	var data []byte
	testenv.Eventually(t, "the helper to be ready", func() bool {
		if p.exited() {
			t.Fatalf("helper exited before it was ready: %v", cmd.ProcessState)
		}
		b, err := os.ReadFile(ready)
		data = b
		return err == nil
	})
	if mode == "spawn" {
		child, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			t.Fatalf("helper wrote %q, want the pid of its child", data)
		}
		p.child = child
	}
	return p
}

// ragWaitGone waits until pid, which need not be a child of the test, is gone or a zombie.
func ragWaitGone(t *testing.T, pid int) {
	t.Helper()
	testenv.Eventually(t, fmt.Sprintf("process %d to be gone", pid), func() bool {
		return !ragAlive(t, pid)
	})
}

// ragAlive reports whether pid is a live process of the current user, zombies left out.
func ragAlive(t *testing.T, pid int) bool {
	t.Helper()
	all, err := ProcessTable("rag-unused")
	if err != nil {
		t.Fatal(err)
	}
	_, ok := all[pid]
	return ok
}

// ragEnv returns the environment state the process table samples for pid with marker.
func ragEnv(t *testing.T, marker string, pid int) EnvState {
	t.Helper()
	all, err := ProcessTable(marker)
	if err != nil {
		t.Fatal(err)
	}
	p, ok := all[pid]
	if !ok {
		t.Fatalf("process %d is not in the process table", pid)
	}
	return p.Env
}

// ragWaitSignal waits until p has exited and returns the signal that ended it.
func ragWaitSignal(t *testing.T, p *ragProc) syscall.Signal {
	t.Helper()
	testenv.Receive(t, fmt.Sprintf("the exit of process %d", p.pid()), p.done)
	ws, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() {
		t.Fatalf("process %d exited with %v, want a signal", p.pid(), p.cmd.ProcessState)
	}
	return ws.Signal()
}

// ragFound returns found sorted by pid without commands, which differ per platform.
func ragFound(found []Leftover) []Leftover {
	ls := slices.Clone(found)
	for i := range ls {
		ls[i].Command = ""
	}
	slices.SortFunc(ls, func(a, b Leftover) int { return a.PID - b.PID })
	return ls
}

// ragGrace is a grace no loaded machine reaches before the processes exit on SIGTERM.
func ragGrace(t *testing.T) time.Duration { return testenv.HangLimit(t) }

func TestReapAttemptGroupsKillsMarkedProcessesAndLeavesRecycledGroupsAlone(t *testing.T) {
	t.Parallel()
	ragSkipUnsupported(t)
	m := NewMarker("test", "rag")
	since := time.Now().Add(-time.Minute)
	marked := ragStart(t, "sleep", m)
	// Started after since in its own group, unmarked and not below the root: a process that
	// took over a recorded group id.
	recycled := ragStart(t, "sleep", "")
	found, err := ReapAttemptGroups([]int{marked.pid(), recycled.pid()}, since, m, -1, ragGrace(t), 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	want := []Leftover{{PID: marked.pid(), Found: "marker"}}
	if got := ragFound(found); !slices.Equal(got, want) {
		t.Fatalf("found %v, want %v", got, want)
	}
	if sig := ragWaitSignal(t, marked); sig != syscall.SIGTERM {
		t.Fatalf("marked process ended by %v, want SIGTERM", sig)
	}
	if recycled.exited() || !ragAlive(t, recycled.pid()) {
		t.Fatalf("unmarked process %d of a recycled group was stopped: %v", recycled.pid(), recycled.cmd.ProcessState)
	}
}

func TestReapAttemptGroupsKillsAHiddenChildThroughItsParentChain(t *testing.T) {
	t.Parallel()
	ragSkipUnsupported(t)
	m := NewMarker("test", "rag")
	since := time.Now().Add(-time.Minute)
	p := ragStart(t, "spawn", m)
	// Where the sampler can read the environment of /bin/sleep it shows the marker the child
	// inherited; where it is hidden (as on some macOS hosts) only the marked parent ties the
	// child to the attempt.
	var childFound string
	switch env := ragEnv(t, m, p.child); env {
	case EnvMarked:
		childFound = "marker"
	case EnvHidden:
		childFound = "parent"
	default:
		t.Fatalf("child %d of a marked process sampled with environment state %v, want marked or hidden", p.child, env)
	}
	found, err := ReapAttemptGroups([]int{p.pid()}, since, m, -1, ragGrace(t), 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	want := ragFound([]Leftover{{PID: p.pid(), Found: "marker"}, {PID: p.child, Found: childFound}})
	if got := ragFound(found); !slices.Equal(got, want) {
		t.Fatalf("found %v, want %v", got, want)
	}
	ragWaitSignal(t, p)
	ragWaitGone(t, p.child)
}

func TestReapAttemptGroupsKillsAHiddenChildOfTheRoot(t *testing.T) {
	t.Parallel()
	ragSkipUnsupported(t)
	m := NewMarker("test", "rag")
	since := time.Now().Add(-time.Minute)
	// The root is unmarked, so a /bin/sleep whose environment is hidden is the attempt's only
	// through its parent. Where its environment is readable it shows no marker and is never
	// reaped: an unmarked readable process may belong to a recycled group.
	root := ragStart(t, "spawn", "")
	env := ragEnv(t, m, root.child)
	if env != EnvHidden && env != EnvUnmarked {
		t.Fatalf("child %d of an unmarked root sampled with environment state %v, want hidden or unmarked", root.child, env)
	}
	found, err := ReapAttemptGroups([]int{root.pid()}, since, m, root.pid(), ragGrace(t), 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	want := []Leftover{}
	if env == EnvHidden {
		want = []Leftover{{PID: root.child, Found: "parent"}}
	}
	if got := ragFound(found); !slices.Equal(got, want) {
		t.Fatalf("found %v, want %v (child environment state %v)", got, want, env)
	}
	if env == EnvHidden {
		ragWaitGone(t, root.child)
	} else if !ragAlive(t, root.child) {
		t.Fatalf("unmarked child %d with a readable environment was stopped", root.child)
	}
	if root.exited() {
		t.Fatalf("unmarked root %d was stopped: %v", root.pid(), root.cmd.ProcessState)
	}
}

func TestReapAttemptGroupsWithinAppliesTheStartWindow(t *testing.T) {
	t.Parallel()
	ragSkipUnsupported(t)
	m := NewMarker("test", "rag")
	since := time.Now().Add(-time.Minute)
	marked := ragStart(t, "sleep", m)
	recycled := ragStart(t, "sleep", "")
	pgids := []int{marked.pid(), recycled.pid()}

	// A window that ended before the processes started finds none of them.
	found, err := ReapAttemptGroupsWithin(pgids, since.Add(-time.Hour), since, m, -1, ragGrace(t), 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 0 {
		t.Fatalf("found %v outside the window, want none", found)
	}
	if marked.exited() {
		t.Fatalf("marked process outside the window was stopped: %v", marked.cmd.ProcessState)
	}

	until := time.Now().Add(time.Hour)
	found, err = ReapAttemptGroupsWithin(pgids, since, until, m, -1, ragGrace(t), 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	want := []Leftover{{PID: marked.pid(), Found: "marker"}}
	if got := ragFound(found); !slices.Equal(got, want) {
		t.Fatalf("found %v, want %v", got, want)
	}
	ragWaitSignal(t, marked)
	if recycled.exited() || !ragAlive(t, recycled.pid()) {
		t.Fatalf("unmarked process %d of a recycled group was stopped: %v", recycled.pid(), recycled.cmd.ProcessState)
	}
}

func TestReapAttemptGroupsWithAnEmptyMarkerFailsAndKillsNothing(t *testing.T) {
	t.Parallel()
	ragSkipUnsupported(t)
	since := time.Now().Add(-time.Minute)
	p := ragStart(t, "sleep", NewMarker("test", "rag"))
	for name, reap := range map[string]func() ([]Leftover, error){
		"ReapAttemptGroups": func() ([]Leftover, error) {
			return ReapAttemptGroups([]int{p.pid()}, since, "", p.pid(), ragGrace(t), 10*time.Millisecond)
		},
		"ReapAttemptGroupsWithin": func() ([]Leftover, error) {
			return ReapAttemptGroupsWithin([]int{p.pid()}, since, time.Now().Add(time.Hour), "", p.pid(), ragGrace(t), 10*time.Millisecond)
		},
	} {
		found, err := reap()
		if err == nil || !strings.Contains(err.Error(), "marker") {
			t.Fatalf("%s with an empty marker: error %v, want one naming the marker", name, err)
		}
		if len(found) != 0 {
			t.Fatalf("%s with an empty marker found %v, want none", name, found)
		}
	}
	if p.exited() || !ragAlive(t, p.pid()) {
		t.Fatalf("process %d was stopped by a reap with an empty marker: %v", p.pid(), p.cmd.ProcessState)
	}
}
