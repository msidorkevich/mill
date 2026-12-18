//go:build darwin || linux

package host

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// pgScript writes an executable shell script and returns its path.
func pgScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ps")
	testenv.WriteExecutable(t, p, []byte("#!/bin/sh\n"+body+"\n"))
	return p
}

// pgPoll calls cond until it is true, failing the test only when it hangs.
func pgPoll(t *testing.T, what string, cond func() bool) {
	t.Helper()
	testenv.Eventually(t, what, cond)
}

// pgProc is a process the test started and waits for in the background.
type pgProc struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (p *pgProc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// pgStart starts argv and kills and waits for it in t.Cleanup.
func pgStart(t *testing.T, argv ...string) *pgProc {
	t.Helper()
	cmd := exec.Command(argv[0], argv[1:]...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &pgProc{cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait() // the exit status is not what these tests check
		close(p.done)
	}()
	t.Cleanup(func() {
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("kill process %d: %v", cmd.Process.Pid, err)
		}
		<-p.done
	})
	return p
}

// pgKillOrphan kills pid, which is not a child of the test, and polls until it is gone.
func pgKillOrphan(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		t.Errorf("kill process %d: %v", pid, err)
		return
	}
	pgPoll(t, fmt.Sprintf("process %d to be gone", pid), func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	})
}

func TestDescendantGroupsReportsGroupsBelowTheRootButNotItsOrMillsGroup(t *testing.T) {
	t.Parallel()
	own, uid := syscall.Getpgrp(), os.Getuid()
	lines := []string{
		fmt.Sprintf("900000 1 900000 %d", uid),       // the root, leading its own group
		fmt.Sprintf("900001 900000 900000 %d", uid),  // child in the root's group: left out
		fmt.Sprintf("900002 900000 %d %d", own, uid), // child in mill's group: left out
		fmt.Sprintf("900003 900001 900003 %d", uid),  // grandchild in its own group
		fmt.Sprintf("900004 900002 900004 %d", uid),  // grandchild below a child in mill's group
		fmt.Sprintf("900005 900003 900003 %d", uid),  // great-grandchild in a known group
		fmt.Sprintf("900006 1 900006 %d", uid),       // not a descendant
		fmt.Sprintf("900007 900006 900007 %d", uid),  // not a descendant
	}
	ps := pgScript(t, "cat <<'EOF'\n"+strings.Join(lines, "\n")+"\nEOF")
	got, err := descendantGroupsFrom(ps, 900000)
	if err != nil {
		t.Fatalf("descendantGroupsFrom: %v", err)
	}
	if want := []int{900003, 900004}; !slices.Equal(got, want) {
		t.Fatalf("descendantGroupsFrom = %v, want %v", got, want)
	}
}

func TestDescendantGroupsFailsWhenPsFailsOrPrintsGarbage(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"ps fails":          "echo 'ps: broken' >&2; exit 1",
		"ps prints garbage": "echo 'not a process list'",
		"ps lacks a column": "echo '1 0 1'",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got, err := descendantGroupsFrom(pgScript(t, body), 1); err == nil {
				t.Fatalf("descendantGroupsFrom = %v, nil, want an error", got)
			}
		})
	}
}

func TestReapGroupsKillsOnlyNewProcessesOfGroupsBelowTheRoot(t *testing.T) {
	t.Parallel()
	start := time.Now()
	dir := t.TempDir()
	pidFile, ready := filepath.Join(dir, "pid"), filepath.Join(dir, "ready")
	script := testenv.PgrunPrefix() + ` /bin/sleep "$3" & echo $! > "$1.tmp" && mv "$1.tmp" "$1"; while [ ! -e "$2" ]; do sleep 0.01; done`
	shell := pgStart(t, "/bin/sh", "-c", script, "sh", pidFile, ready, sleepUntilKilled)

	var sleeper int
	pgPoll(t, "the shell to start the sleeper", func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		sleeper, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil
	})
	t.Cleanup(func() { pgKillOrphan(t, sleeper) }) // runs before the shell's cleanup

	// A pgrun sleeper the test starts itself, outside the shell.
	other := pgStart(t, append(testenv.PgrunArgv(), "/bin/sleep", sleepUntilKilled)...)
	// Taken after the process started, so its start time is never later, however long
	// the steps around it take.
	otherStarted := time.Now()

	var mu sync.Mutex
	var watched []int
	w := StartGroupWatch(shell.cmd.Process.Pid, 2*time.Millisecond, func(pgid int, since time.Time) {
		mu.Lock()
		defer mu.Unlock()
		watched = append(watched, pgid)
	}, func(err error) { t.Errorf("group watch: %v", err) })
	pgPoll(t, "the watch to see the sleeper's group", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Contains(watched, sleeper)
	})
	groups := w.Stop()
	if !slices.Contains(groups, sleeper) || slices.Contains(groups, other.cmd.Process.Pid) || slices.Contains(groups, syscall.Getpgrp()) {
		t.Fatalf("watched groups %v, want the sleeper's group %d and neither %d nor mill's group", groups, sleeper, other.cmd.Process.Pid)
	}
	direct, err := DescendantGroups(shell.cmd.Process.Pid)
	if err != nil || !slices.Contains(direct, sleeper) {
		t.Fatalf("DescendantGroups = %v, %v, want the sleeper's group %d", direct, err, sleeper)
	}

	// A process of a recorded group that started before since is left alone. Its start time
	// may read up to a second early but never late, so two seconds after otherStarted is
	// after it whenever this runs.
	pgPoll(t, "the other sleeper to lead its own group", func() bool {
		g, err := syscall.Getpgid(other.cmd.Process.Pid)
		return err == nil && g == other.cmd.Process.Pid
	})
	old, err := ReapGroups([]int{other.cmd.Process.Pid}, otherStarted.Add(2*time.Second), testenv.HangLimit(t), 5*time.Millisecond)
	if err != nil || len(old) != 0 {
		t.Fatalf("ReapGroups of an older process = %v, %v, want none found and no error", old, err)
	}

	if err := os.WriteFile(ready, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	testenv.Receive(t, "the exit of the shell", shell.done)

	// The sleeper started after start, so it is in the window however long the steps took;
	// it ends on SIGTERM, so the grace is one no machine reaches.
	found, err := ReapGroups(groups, start.Truncate(time.Second), testenv.HangLimit(t), 5*time.Millisecond)
	if err != nil {
		t.Fatalf("ReapGroups: %v", err)
	}
	if want := []Leftover{{PID: sleeper, Command: "sleep", Found: "group"}}; !slices.Equal(found, want) {
		t.Fatalf("ReapGroups found %v, want %v", found, want)
	}
	pgPoll(t, "the sleeper to be gone", func() bool {
		return errors.Is(syscall.Kill(sleeper, 0), syscall.ESRCH)
	})
	if other.exited() {
		t.Fatal("the sleeper outside the shell was stopped")
	}
}

func TestGroupProcessesWithNoGroupsFindsNone(t *testing.T) {
	t.Parallel()
	if got, err := GroupProcesses(nil, time.Now()); err != nil || len(got) != 0 {
		t.Fatalf("GroupProcesses(nil) = %v, %v, want none and no error", got, err)
	}
}

func TestGroupWatchReportsEachNewGroupOnceAndTheFirstErrorOnce(t *testing.T) {
	t.Parallel()
	var calls atomic.Int64
	sample := func() ([]int, error) {
		switch n := calls.Add(1); {
		case n == 1:
			return []int{5}, nil
		case n == 2 || n == 4:
			return nil, errors.New("ps broke")
		case n == 3:
			return []int{7, 5}, nil
		default:
			return []int{5, 7}, nil
		}
	}
	var mu sync.Mutex
	var onGroup []int
	var sinces []time.Time
	var errs []error
	begin := time.Now()
	w := startGroupWatch(begin, sample, 2*time.Millisecond, func(pgid int, since time.Time) {
		mu.Lock()
		defer mu.Unlock()
		onGroup = append(onGroup, pgid)
		sinces = append(sinces, since)
	}, func(err error) {
		mu.Lock()
		defer mu.Unlock()
		errs = append(errs, err)
	})
	if calls.Load() < 1 {
		t.Fatal("StartGroupWatch returned before the first sample")
	}
	pgPoll(t, "six samples", func() bool { return calls.Load() >= 6 })
	groups := w.Stop()
	after := calls.Load()

	if want := []int{5, 7}; !slices.Equal(groups, want) {
		t.Fatalf("Stop = %v, want %v", groups, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []int{5, 7}; !slices.Equal(onGroup, want) {
		t.Fatalf("onGroup calls %v, want %v", onGroup, want)
	}
	for _, s := range sinces {
		if !s.Equal(w.Since()) {
			t.Fatalf("onGroup since %v, want %v", s, w.Since())
		}
	}
	if want := begin.Truncate(time.Second); !w.Since().Equal(want) {
		t.Fatalf("Since = %v, want the start time %v truncated to the second, %v", w.Since(), begin, want)
	}
	if len(errs) != 1 {
		t.Fatalf("onErr calls %v, want exactly one", errs)
	}
	if got := calls.Load(); got != after {
		t.Fatalf("%d samples after Stop, want none", got-after)
	}
	if again := w.Stop(); !slices.Equal(again, groups) {
		t.Fatalf("second Stop = %v, want %v", again, groups)
	}
}

// lo2StartSleeper starts a shell that starts /bin/sleep, until it is killed, in its own process group and
// waits for it, and returns the shell's pid and the sleeper's once the sleeper leads its
// group. Both are killed when the test ends.
func lo2StartSleeper(t *testing.T) (shell, sleeper int) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := testenv.PgrunPrefix() + ` /bin/sleep "$2" & echo $! > "$1.tmp" && mv "$1.tmp" "$1"; wait`
	p := pgStart(t, "/bin/sh", "-c", script, "sh", pidFile, sleepUntilKilled)
	pgPoll(t, "the shell to start the sleeper", func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		sleeper, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil
	})
	t.Cleanup(func() { pgKillOrphan(t, sleeper) })
	pgPoll(t, "the sleeper to lead its own group", func() bool {
		g, err := syscall.Getpgid(sleeper)
		return err == nil && g == sleeper
	})
	return p.cmd.Process.Pid, sleeper
}

// A loaded machine starts the watch well after the worker. A process the worker started
// before then is the worker's all the same.
func TestGroupWatchStartedLateStillReapsWhatTheWorkerStartedBefore(t *testing.T) {
	t.Parallel()
	root, sleeper := lo2StartSleeper(t)
	started := time.Now()
	// Start times have whole seconds and may read up to a second early.
	pgPoll(t, "the clock to leave the second the sleeper started in", func() bool {
		return time.Now().Unix() >= started.Unix()+2
	})

	w := StartGroupWatch(root, time.Hour, func(int, time.Time) {}, func(err error) { t.Errorf("group watch: %v", err) })
	groups := w.Stop()
	if !slices.Contains(groups, sleeper) {
		t.Fatalf("watched groups %v, want the sleeper's group %d", groups, sleeper)
	}
	found, err := ReapGroups([]int{sleeper}, w.Since(), testenv.HangLimit(t), 5*time.Millisecond)
	if err != nil {
		t.Fatalf("ReapGroups: %v", err)
	}
	if len(found) != 1 || found[0].PID != sleeper {
		t.Fatalf("ReapGroups found %v, want the sleeper %d", found, sleeper)
	}
}

func TestGroupWatchOfAProcessThatIsGoneCountsFromNow(t *testing.T) {
	t.Parallel()
	p := pgStart(t, "/bin/sh", "-c", "exit 0")
	<-p.done
	before := time.Now().Truncate(time.Second)
	w := StartGroupWatch(p.cmd.Process.Pid, time.Hour, func(int, time.Time) {}, func(err error) { t.Errorf("group watch: %v", err) })
	w.Stop()
	if w.Since().Before(before) {
		t.Fatalf("Since = %v, want the time the watch started, at least %v", w.Since(), before)
	}
}

func TestMergeLeftoversDropsGroupEntriesOfMarkerPids(t *testing.T) {
	t.Parallel()
	marker := []Leftover{{PID: 1, Command: "node", Found: "marker"}, {PID: 2, Command: "sleep", Found: "marker"}}
	group := []Leftover{{PID: 2, Command: "sleep", Found: "group"}, {PID: 3, Command: "vite", Found: "group"}}
	want := []Leftover{marker[0], marker[1], group[1]}
	if got := MergeLeftovers(marker, group); !slices.Equal(got, want) {
		t.Fatalf("MergeLeftovers = %v, want %v", got, want)
	}
}

func TestReapGroupsKillsAProcessThatIgnoresTermAfterGrace(t *testing.T) {
	t.Parallel()
	since := time.Now().Truncate(time.Second)
	p := reapStart(t, reapSleepBin(t), "", true)
	const grace = 300 * time.Millisecond
	begin := time.Now()
	found, err := ReapGroups([]int{p.pid()}, since, grace, 5*time.Millisecond)
	if err != nil {
		t.Fatalf("ReapGroups: %v", err)
	}
	if elapsed := time.Since(begin); elapsed < grace {
		t.Fatalf("ReapGroups returned after %v, before the grace of %v", elapsed, grace)
	}
	if want := []Leftover{{PID: p.pid(), Command: "sleep", Found: "group"}}; !slices.Equal(found, want) {
		t.Fatalf("found %v, want %v", found, want)
	}
	if sig := reapWaitExit(t, p); sig != syscall.SIGKILL {
		t.Fatalf("process ended by %v, want SIGKILL", sig)
	}
}

func TestGroupsWithinWindowLeaveReusedGroupsAndLateProcessesAlone(t *testing.T) {
	since := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	until := since.Add(30 * time.Minute)
	procs := []GroupProcess{
		// Group 100: its leader started in the window, one member after it.
		{PID: 100, PGID: 100, Start: since.Add(time.Minute), Command: "agent"},
		{PID: 101, PGID: 100, Start: since.Add(2 * time.Minute), Command: "go"},
		{PID: 102, PGID: 100, Start: until.Add(time.Hour), Command: "late"},
		// Group 200: its leader started after the window, so the id was reused; the
		// member that started inside the window is left alone too.
		{PID: 200, PGID: 200, Start: until.Add(time.Second), Command: "zsh"},
		{PID: 201, PGID: 200, Start: since.Add(time.Minute), Command: "vim"},
		// Group 300: its leader started before the window.
		{PID: 300, PGID: 300, Start: since.Add(-time.Hour), Command: "zsh"},
		{PID: 301, PGID: 300, Start: since.Add(time.Minute), Command: "make"},
		// Group 400: its leader is gone; one member started before the window.
		{PID: 401, PGID: 400, Start: since.Add(-time.Second), Command: "early"},
		{PID: 402, PGID: 400, Start: until, Command: "sleep"},
	}
	got := withinWindow(procs, since, until)
	want := []Leftover{{PID: 100, Command: "agent"}, {PID: 101, Command: "go"}, {PID: 402, Command: "sleep"}}
	if !slices.Equal(got, want) {
		t.Fatalf("withinWindow = %v, want %v", got, want)
	}
}
