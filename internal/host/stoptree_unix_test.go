//go:build unix

package host

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// sttHelperEnv turns the test binary into a process of a tree for StopTree:
//   - "hold" writes a line to stdout once ready and lives until it is killed;
//   - "hold-ignore-term" does the same after ignoring SIGTERM;
//   - "root" starts three hold children of itself: one in a process group of its own, one in
//     a session of its own and one in its own group that ignores SIGTERM. Once all are ready
//     it writes their pids, in that order, to the file named in sttPidsEnv and lives until it
//     is killed.
const (
	sttHelperEnv = "MILL_TEST_STT_HELPER"
	sttPidsEnv   = "MILL_TEST_STT_PIDS"
)

func init() {
	switch os.Getenv(sttHelperEnv) {
	case "":
		return
	case "hold":
	case "hold-ignore-term":
		signal.Ignore(syscall.SIGTERM)
	case "root":
		sttRoot()
	default:
		sttFail(fmt.Errorf("unknown mode %q", os.Getenv(sttHelperEnv)))
	}
	if _, err := os.Stdout.WriteString("ready\n"); err != nil {
		sttFail(err)
	}
	for {
		time.Sleep(time.Hour)
	}
}

func sttFail(err error) {
	os.Stderr.WriteString("stt helper: " + err.Error() + "\n")
	os.Exit(127)
}

// sttRoot starts the children of the root helper, waits until each is ready and writes their
// pids to the barrier file.
func sttRoot() {
	exe, err := os.Executable()
	if err != nil {
		sttFail(err)
	}
	children := []struct {
		mode string
		attr *syscall.SysProcAttr
	}{
		{"hold", &syscall.SysProcAttr{Setpgid: true}},
		{"hold", &syscall.SysProcAttr{Setsid: true}},
		{"hold-ignore-term", nil},
	}
	var pids []string
	for _, c := range children {
		cmd := exec.Command(exe)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), sttHelperEnv + "=" + c.mode}
		cmd.SysProcAttr = c.attr
		cmd.Stderr = os.Stderr
		out, err := cmd.StdoutPipe()
		if err != nil {
			sttFail(err)
		}
		if err := cmd.Start(); err != nil {
			sttFail(err)
		}
		if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
			sttFail(fmt.Errorf("child %s: %w", c.mode, err))
		}
		pids = append(pids, strconv.Itoa(cmd.Process.Pid))
	}
	file := os.Getenv(sttPidsEnv)
	if err := os.WriteFile(file+".tmp", []byte(strings.Join(pids, " ")), 0o644); err != nil {
		sttFail(err)
	}
	if err := os.Rename(file+".tmp", file); err != nil {
		sttFail(err)
	}
	for {
		time.Sleep(time.Hour)
	}
}

// sttProc is a helper process the test started.
type sttProc struct {
	cmd  *exec.Cmd
	done chan struct{} // closed once the process has been waited for
}

func (p *sttProc) pid() int { return p.cmd.Process.Pid }

// sttStart starts the test binary in mode in a process group of its own; it is killed with
// its group when the test ends. For "hold" it waits until the process is ready.
func sttStart(t *testing.T, mode string, env ...string) *sttProc {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), sttHelperEnv + "=" + mode}, env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &sttProc{cmd: cmd, done: make(chan struct{})}
	ready := make(chan error, 1)
	go func() {
		_, err := bufio.NewReader(out).ReadString('\n')
		ready <- err
		_ = cmd.Wait() // the outcome is read from cmd.ProcessState
		close(p.done)
	}()
	t.Cleanup(func() {
		if err := syscall.Kill(-p.pid(), syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("kill process group %d: %v", p.pid(), err)
		}
		<-p.done
	})
	if mode == "hold" {
		if err := testenv.Receive(t, fmt.Sprintf("helper %d to be ready", p.pid()), ready); err != nil {
			t.Fatalf("helper %d did not get ready: %v", p.pid(), err)
		}
	}
	return p
}

// sttStartTree starts the root helper and returns it with the pids of its children: in a
// group of their own, in a session of their own, and ignoring SIGTERM. The children are
// killed when the test ends.
func sttStartTree(t *testing.T) (root *sttProc, group, session, ignoring int) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "pids")
	root = sttStart(t, "root", sttPidsEnv+"="+file)
	end := testenv.End{What: "the root helper exited", C: root.done}
	var data []byte
	testenv.EventuallyUntil(t, "the root helper to write the pids of its children", func() bool {
		var err error
		data, err = os.ReadFile(file)
		return err == nil
	}, end)
	var pids []int
	for _, f := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(f)
		if err != nil {
			t.Fatalf("root helper wrote %q, want three pids", data)
		}
		pids = append(pids, pid)
	}
	if len(pids) != 3 {
		t.Fatalf("root helper wrote %q, want three pids", data)
	}
	t.Cleanup(func() {
		for _, pid := range pids {
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				t.Errorf("kill process %d: %v", pid, err)
			}
		}
	})
	return root, pids[0], pids[1], pids[2]
}

// sttGone reports whether pid no longer runs: signal 0 finds no process, or it is a zombie.
func sttGone(t *testing.T, pid int) bool {
	t.Helper()
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return true
	}
	state, _, err := procState(pid)
	if errors.Is(err, errProcGone) {
		return true
	}
	if err != nil {
		t.Fatalf("read the state of process %d: %v", pid, err)
	}
	return strings.HasPrefix(state, "Z")
}

// sttClock is a fake clock the test advances: each sleep hands its duration to the test on
// slept and waits until the test has advanced now and sends on wake.
type sttClock struct {
	mu    sync.Mutex
	now   time.Time
	slept chan time.Duration
	wake  chan struct{}
}

func sttNewClock() *sttClock {
	return &sttClock{now: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), slept: make(chan time.Duration), wake: make(chan struct{})}
}

func (c *sttClock) clock() rclkClock {
	return rclkClock{
		now: func() time.Time {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.now
		},
		sleep: func(d time.Duration) {
			c.slept <- d
			<-c.wake
		},
	}
}

func (c *sttClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestStopTreeStopsGroupsAndSessionsOfDescendantsAndKillsAfterGrace(t *testing.T) {
	t.Parallel()
	outside := sttStart(t, "hold")
	root, group, session, ignoring := sttStartTree(t)
	for _, pid := range []int{group, session} {
		if g, err := syscall.Getpgid(pid); err != nil || g != pid {
			t.Fatalf("child %d is in group %d (%v), want a group of its own", pid, g, err)
		}
	}
	if s, _, errno := syscall.RawSyscall(syscall.SYS_GETSID, uintptr(session), 0, 0); errno != 0 || int(s) != session {
		t.Fatalf("child %d is in session %d (%v), want a session of its own", session, s, errno)
	}

	const grace, poll = 10 * time.Minute, time.Minute
	clk := sttNewClock()
	errc := make(chan error, 1)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		errc <- stopTree(root.pid(), grace, poll, clk.clock(), func() (map[int]ProcInfo, error) { return ProcessTable("") })
	}()
	end := testenv.End{What: "stopTree returned", C: returned}

	// SIGTERM has been sent once stopTree first sleeps.
	d := testenv.ReceiveUntil(t, "stopTree to wait out the grace", clk.slept, end)
	for _, pid := range []int{root.pid(), group, session} {
		testenv.EventuallyUntil(t, fmt.Sprintf("process %d to exit on SIGTERM", pid), func() bool { return sttGone(t, pid) }, end)
	}
	var advanced time.Duration
	for {
		if sttGone(t, ignoring) {
			t.Fatalf("the child ignoring SIGTERM is gone after %v of the grace of %v, want it alive until the grace has passed", advanced, grace)
		}
		clk.advance(d)
		advanced += d
		testenv.SendUntil(t, "stopTree to wake", clk.wake, struct{}{}, end)
		select {
		case d = <-clk.slept:
			continue
		case <-returned:
		}
		break
	}
	if err := <-errc; err != nil {
		t.Fatalf("StopTree: %v", err)
	}
	if advanced < grace {
		t.Fatalf("StopTree returned after %v on the clock, want at least the grace of %v", advanced, grace)
	}
	testenv.Eventually(t, fmt.Sprintf("process %d to be killed after the grace", ignoring), func() bool { return sttGone(t, ignoring) })

	select {
	case <-outside.done:
		t.Fatalf("process %d outside the tree was stopped: %v", outside.pid(), outside.cmd.ProcessState)
	default:
	}
	if sttGone(t, outside.pid()) {
		t.Fatalf("process %d outside the tree is gone", outside.pid())
	}
}

func TestStopTreeReturnsAtOnceWhenEveryProcessExitsOnTerm(t *testing.T) {
	t.Parallel()
	outside := sttStart(t, "hold")
	root := sttStart(t, "hold")
	clk := sttNewClock()
	errc := make(chan error, 1)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		errc <- stopTree(root.pid(), time.Hour, time.Minute, clk.clock(), func() (map[int]ProcInfo, error) { return ProcessTable("") })
	}()
	end := testenv.End{What: "stopTree returned", C: returned}
	// The clock only advances by the sleeps; however many polls it takes, it never reaches the grace.
	for {
		select {
		case d := <-clk.slept:
			clk.advance(d)
			testenv.SendUntil(t, "stopTree to wake", clk.wake, struct{}{}, end)
			continue
		case <-returned:
		}
		break
	}
	if err := <-errc; err != nil {
		t.Fatalf("StopTree: %v", err)
	}
	testenv.Receive(t, "the exit of the root", root.done)
	if st, ok := root.cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || !st.Signaled() || st.Signal() != syscall.SIGTERM {
		t.Fatalf("root exited with %v, want SIGTERM", root.cmd.ProcessState)
	}
	if sttGone(t, outside.pid()) {
		t.Fatalf("process %d outside the tree is gone", outside.pid())
	}
}

func TestStopTreeOfAProcessThatIsGoneIsNoError(t *testing.T) {
	t.Parallel()
	pid := startZombie(t)
	if err := StopTree(pid, StopGrace, 10*time.Millisecond); err != nil {
		t.Fatalf("StopTree(zombie %d): %v, want no error", pid, err)
	}
}

func TestStopTreeSignalsADescendantOfAnUnrelatedGroupOnItsOwn(t *testing.T) {
	t.Parallel()
	const own = 50
	all := map[int]ProcInfo{
		100: {PID: 100, PPID: 1, PGID: 100},   // root
		101: {PID: 101, PPID: 100, PGID: 100}, // in the root's group
		102: {PID: 102, PPID: 100, PGID: 102}, // group of its own
		103: {PID: 103, PPID: 102, PGID: 102}, // in a descendant's group
		104: {PID: 104, PPID: 100, PGID: 200}, // joined a group whose leader is not in the tree
		105: {PID: 105, PPID: 100, PGID: own}, // in the caller's group
		200: {PID: 200, PPID: 1, PGID: 200},   // unrelated leader
		201: {PID: 201, PPID: 1, PGID: 201},   // unrelated
	}
	tree := stopTreeMembers(all, 100)
	got := stopTreeTargets(all, tree, 100, 100, own)
	if want := []int{100, 102}; !slices.Equal(got.groups, want) {
		t.Errorf("groups = %v, want %v", got.groups, want)
	}
	if want := []int{104, 105}; !slices.Equal(got.pids, want) {
		t.Errorf("pids = %v, want %v", got.pids, want)
	}
}
