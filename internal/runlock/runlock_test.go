package runlock

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestAcquireIsExclusiveAndReleasable(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	l, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Acquire(path)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprint(os.Getpid())) || !strings.Contains(err.Error(), "another mill run is active") {
		t.Fatalf("second Acquire err = %v, want error naming pid %d", err, os.Getpid())
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	l2, err := Acquire(path)
	if err != nil {
		t.Fatalf("Acquire after Release: %v", err)
	}
	if err := l2.Release(); err != nil {
		t.Fatal(err)
	}
}

// holdUntilParentGone blocks a helper process until its stdin, a pipe from the test that
// started it, ends: when the test closes it or exits. A helper killed by its test never gets
// here; one whose test is gone ends instead of being left behind. It never ends on a timer.
func holdUntilParentGone() {
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		fmt.Println("ERR read stdin:", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// TestHelperHoldLock is run as a child process by TestKilledHolderFreesLock.
func TestHelperHoldLock(t *testing.T) {
	t.Parallel()
	path := os.Getenv("RUNLOCK_TEST_PATH")
	if path == "" {
		t.Skip("helper process only")
	}
	sc := Scope{Goal: os.Getenv("RUNLOCK_TEST_GOAL"), Task: os.Getenv("RUNLOCK_TEST_TASK")}
	if _, err := AcquireScoped(path, sc); err != nil {
		fmt.Println("ERR", err)
		os.Exit(1)
	}
	fmt.Println("LOCKED")
	holdUntilParentGone()
}

func TestKilledHolderFreesLock(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	cmd := exec.Command(os.Args[0], "-test.timeout=0", "-test.run=^TestHelperHoldLock$")
	cmd.Env = append(os.Environ(), "RUNLOCK_TEST_PATH="+path)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	// The helper holds until its stdin ends: when it is killed first or this process exits.
	if _, err := cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "LOCKED" {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("child did not lock: %q %v", line, err)
	}
	_, err = Acquire(path)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprint(cmd.Process.Pid)) {
		t.Fatalf("Acquire while child holds = %v, want error naming pid %d", err, cmd.Process.Pid)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	cmd.Wait()
	l, err := Acquire(path)
	if err != nil {
		t.Fatalf("lock still held right after the holder was killed: %v", err)
	}
	l.Release()
}

func TestSecondAcquireInSameProcessFailsAndKeepsLock(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	l, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if _, err := Acquire(path); err == nil || !strings.Contains(err.Error(), "already holds run lock") {
		t.Fatalf("second Acquire err = %v, want already-held error", err)
	}
	// A different process must still see the lock held.
	cmd := exec.Command(os.Args[0], "-test.timeout=0", "-test.run=^TestHelperHoldLock$")
	cmd.Env = append(os.Environ(), "RUNLOCK_TEST_PATH="+path)
	out, err := cmd.Output()
	if err == nil || !strings.Contains(string(out), "ERR") || !strings.Contains(string(out), fmt.Sprint(os.Getpid())) {
		t.Fatalf("child Acquire = %q, %v; want failure naming pid %d", out, err, os.Getpid())
	}
}

// TestHelperHoldLockWithChild locks, starts a child that reads fd 3 (a pipe the test keeps
// open until its cleanup or its process ends), then waits to be killed.
func TestHelperHoldLockWithChild(t *testing.T) {
	t.Parallel()
	path := os.Getenv("RUNLOCK_TEST_PATH")
	if path == "" {
		t.Skip("helper process only")
	}
	if _, err := Acquire(path); err != nil {
		fmt.Println("ERR", err)
		os.Exit(1)
	}
	// The child reads the test's separate pipe, not the helper's stdin: killing and reaping
	// the helper closes its stdin pipe, but this one stays open until the test closes it.
	sleeper := exec.Command("cat")
	sleeper.Stdin = os.NewFile(3, "child-hold")
	if err := sleeper.Start(); err != nil {
		fmt.Println("ERR", err)
		os.Exit(1)
	}
	fmt.Println("LOCKED", sleeper.Process.Pid)
	holdUntilParentGone()
}

func TestChildOfKilledHolderDoesNotKeepLock(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	cmd := exec.Command(os.Args[0], "-test.timeout=0", "-test.run=^TestHelperHoldLockWithChild$")
	cmd.Env = append(os.Environ(), "RUNLOCK_TEST_PATH="+path)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	// The helper holds until its stdin ends: when it is killed first or this process exits.
	if _, err := cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	// The helper's child runs until this pipe's write end closes: in this test's cleanup, or
	// when this process exits. cmd.Wait does not close it.
	childHold, childRelease, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { childRelease.Close() })
	cmd.ExtraFiles = []*os.File{childHold}
	err = cmd.Start()
	childHold.Close()
	if err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	f := strings.Fields(line)
	if err != nil || len(f) != 2 || f[0] != "LOCKED" {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("child did not lock: %q %v", line, err)
	}
	sleeperPid, _ := strconv.Atoi(f[1])
	defer syscall.Kill(sleeperPid, syscall.SIGKILL)
	cmd.Process.Kill()
	cmd.Wait()
	if err := syscall.Kill(sleeperPid, 0); err != nil {
		t.Fatalf("sleep child not running: %v", err)
	}
	l, err := Acquire(path)
	if err != nil {
		t.Fatalf("Acquire while holder's child still runs: %v", err)
	}
	l.Release()
}

func TestHeldFalseForMissingOrUnlockedFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if pid, held, err := Held(filepath.Join(dir, "missing.lock")); err != nil || held || pid != 0 {
		t.Fatalf("Held(missing) = %d, %v, %v; want 0, false, nil", pid, held, err)
	}
	path := filepath.Join(dir, "run.lock")
	l, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	if pid, held, err := Held(path); err != nil || held || pid != 0 {
		t.Fatalf("Held(unlocked) = %d, %v, %v; want 0, false, nil", pid, held, err)
	}
}

func TestHeldReportsOwnProcessAndKeepsLock(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	l, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	pid, held, err := Held(path)
	if err != nil || !held || pid != os.Getpid() {
		t.Fatalf("Held = %d, %v, %v; want %d, true, nil", pid, held, err, os.Getpid())
	}
	if _, err := Acquire(path); err == nil {
		t.Fatal("second Acquire succeeded after Held; Held dropped the lock")
	}
}

func TestHeldReportsChildHolder(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	cmd := exec.Command(os.Args[0], "-test.timeout=0", "-test.run=^TestHelperHoldLock$")
	cmd.Env = append(os.Environ(), "RUNLOCK_TEST_PATH="+path)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	// The helper holds until its stdin ends: when it is killed first or this process exits.
	if _, err := cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
	}()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "LOCKED" {
		t.Fatalf("child did not lock: %q %v", line, err)
	}
	pid, held, err := Held(path)
	if err != nil || !held || pid != cmd.Process.Pid {
		t.Fatalf("Held = %d, %v, %v; want %d, true, nil", pid, held, err, cmd.Process.Pid)
	}
}

func TestHeldErrorsOnUnreadablePath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "plain")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// A path below a regular file cannot be opened; that is not "missing".
	if pid, held, err := Held(filepath.Join(file, "run.lock")); err == nil || held || pid != 0 {
		t.Fatalf("Held(unreadable) = %d, %v, %v; want an error", pid, held, err)
	}
}

func TestHolderReturnsOwnScopeAndKeepsLock(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	l, err := AcquireScoped(path, Scope{Goal: "g1"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	pid, sc, held, err := Holder(path)
	if err != nil || !held || pid != os.Getpid() || sc.Goal != "g1" || sc.Task != "" || len(sc.Joined) != 0 || sc.RunID != l.RunID() {
		t.Fatalf("Holder = %d, %+v, %v, %v; want %d, goal g1, true, nil", pid, sc, held, err, os.Getpid())
	}
	// A different process must still see the lock held: Holder did not close it.
	cmd := exec.Command(os.Args[0], "-test.timeout=0", "-test.run=^TestHelperHoldLock$")
	cmd.Env = append(os.Environ(), "RUNLOCK_TEST_PATH="+path)
	out, err := cmd.Output()
	if err == nil || !strings.Contains(string(out), "ERR") {
		t.Fatalf("child Acquire after Holder = %q, %v; want failure, the lock was dropped", out, err)
	}
}

// startHolder runs TestHelperHoldLock in a child holding path with the given scope.
func startHolder(t *testing.T, path string, sc Scope) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.timeout=0", "-test.run=^TestHelperHoldLock$")
	cmd.Env = append(os.Environ(), "RUNLOCK_TEST_PATH="+path, "RUNLOCK_TEST_GOAL="+sc.Goal, "RUNLOCK_TEST_TASK="+sc.Task)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	// The helper holds until its stdin ends: when it is killed first or this process exits.
	if _, err := cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "LOCKED" {
		t.Fatalf("child did not lock: %q %v", line, err)
	}
	return cmd
}

func TestHolderReadsOtherProcessScope(t *testing.T) {
	t.Parallel()
	for _, want := range []Scope{{Goal: "g1"}, {Task: "adhoc/t"}, {}} {
		path := filepath.Join(t.TempDir(), "run.lock")
		cmd := startHolder(t, path, want)
		pid, sc, held, err := Holder(path)
		if err != nil || !held || pid != cmd.Process.Pid || sc.Goal != want.Goal || sc.Task != want.Task || len(sc.Joined) != 0 || !strings.HasPrefix(sc.RunID, fmt.Sprint(cmd.Process.Pid)+"-") {
			t.Fatalf("Holder = %d, %+v, %v, %v; want %d, %+v, true, nil", pid, sc, held, err, cmd.Process.Pid, want)
		}
	}
}

func TestAcquireContentionNamesPidOfScopedHolder(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	cmd := startHolder(t, path, Scope{Goal: "g1"})
	_, err := Acquire(path)
	want := fmt.Sprintf("another mill run is active (pid %d, lock ", cmd.Process.Pid)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Acquire while scoped child holds = %v, want error containing %q", err, want)
	}
}

func TestHolderFalseForMissingOrUnlockedFileAndErrorsOnUnreadable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if pid, sc, held, err := Holder(filepath.Join(dir, "missing.lock")); err != nil || held || pid != 0 || !reflect.DeepEqual(sc, Scope{}) {
		t.Fatalf("Holder(missing) = %d, %+v, %v, %v; want not held", pid, sc, held, err)
	}
	path := filepath.Join(dir, "run.lock")
	l, err := AcquireScoped(path, Scope{Goal: "g1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	if pid, sc, held, err := Holder(path); err != nil || held || pid != 0 || !reflect.DeepEqual(sc, Scope{}) {
		t.Fatalf("Holder(unlocked) = %d, %+v, %v, %v; want not held", pid, sc, held, err)
	}
	file := filepath.Join(dir, "plain")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, held, err := Holder(filepath.Join(file, "run.lock")); err == nil || held {
		t.Fatalf("Holder(unreadable) = %v, %v; want an error", held, err)
	}
}

// TestHelperHoldLockJoined is run as a child process: it acquires the lock for
// RUNLOCK_TEST_GOAL, joins each goal of the comma-separated RUNLOCK_TEST_JOIN, prints
// "LOCKED <run id>" and waits to be killed.
func TestHelperHoldLockJoined(t *testing.T) {
	t.Parallel()
	path := os.Getenv("RUNLOCK_TEST_JOINED_PATH")
	if path == "" {
		t.Skip("helper process only")
	}
	l, err := AcquireScoped(path, Scope{Goal: os.Getenv("RUNLOCK_TEST_GOAL")})
	if err != nil {
		fmt.Println("ERR", err)
		os.Exit(1)
	}
	for _, g := range strings.Split(os.Getenv("RUNLOCK_TEST_JOIN"), ",") {
		if err := l.Join(g); err != nil {
			fmt.Println("ERR", err)
			os.Exit(1)
		}
	}
	fmt.Println("LOCKED", l.RunID())
	holdUntilParentGone()
}

func TestJoinedGoalsAndRunIDReadFromOtherProcess(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	cmd := exec.Command(os.Args[0], "-test.timeout=0", "-test.run=^TestHelperHoldLockJoined$")
	cmd.Env = append(os.Environ(), "RUNLOCK_TEST_JOINED_PATH="+path, "RUNLOCK_TEST_GOAL=g1", "RUNLOCK_TEST_JOIN=g2,g3,g2,g1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	// The helper holds until its stdin ends: when it is killed first or this process exits.
	if _, err := cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	f := strings.Fields(line)
	if err != nil || len(f) != 2 || f[0] != "LOCKED" {
		t.Fatalf("child did not lock: %q %v", line, err)
	}
	pid, sc, held, err := Holder(path)
	if sc.Started.IsZero() {
		t.Fatalf("Holder scope %+v has no start time", sc)
	}
	want := Scope{Goal: "g1", Joined: []string{"g2", "g3"}, RunID: f[1], Started: sc.Started}
	if err != nil || !held || pid != cmd.Process.Pid || !reflect.DeepEqual(sc, want) {
		t.Fatalf("Holder = %d, %+v, %v, %v; want %d, %+v, true, nil", pid, sc, held, err, cmd.Process.Pid, want)
	}
	if !strings.HasPrefix(f[1], fmt.Sprint(cmd.Process.Pid)+"-") {
		t.Fatalf("RunID = %q, want prefix <child pid>-", f[1])
	}
}

func TestJoinUpdatesHolderAndKeepsLock(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	l, err := AcquireScoped(path, Scope{Goal: "g1", RunID: "caller-supplied"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if l.RunID() == "caller-supplied" || !strings.HasPrefix(l.RunID(), fmt.Sprint(os.Getpid())+"-") {
		t.Fatalf("RunID = %q, want <pid>-<nanos> generated by AcquireScoped", l.RunID())
	}
	if err := l.Join("g2"); err != nil {
		t.Fatal(err)
	}
	pid, sc, held, err := Holder(path)
	want := Scope{Goal: "g1", Joined: []string{"g2"}, RunID: l.RunID(), Started: l.sc.Started}
	if err != nil || !held || pid != os.Getpid() || !reflect.DeepEqual(sc, want) {
		t.Fatalf("Holder after Join = %d, %+v, %v, %v; want %d, %+v, true, nil", pid, sc, held, err, os.Getpid(), want)
	}
	data := readOwnLock(t, l)
	wantFile := fmt.Sprintf("%d\ngoal=g1\nrun=%s\nstarted=%s\njoined=g2\n", os.Getpid(), l.RunID(), l.sc.Started.Format(time.RFC3339))
	if data != wantFile {
		t.Fatalf("lock file after Join = %q, want %q", data, wantFile)
	}
	// A different process must still see the lock held: Join did not close the file.
	cmd := exec.Command(os.Args[0], "-test.timeout=0", "-test.run=^TestHelperHoldLock$")
	cmd.Env = append(os.Environ(), "RUNLOCK_TEST_PATH="+path)
	out, err := cmd.Output()
	if err == nil || !strings.Contains(string(out), "ERR") || !strings.Contains(string(out), fmt.Sprint(os.Getpid())) {
		t.Fatalf("child Acquire after Join = %q, %v; want failure naming pid %d", out, err, os.Getpid())
	}
}

func TestJoinOfCoveredGoalDoesNotDuplicate(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	l, err := AcquireScoped(path, Scope{Goal: "g1"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	for _, g := range []string{"g2", "g1", "g2", "g3", "g3"} {
		if err := l.Join(g); err != nil {
			t.Fatal(err)
		}
	}
	_, sc, _, err := Holder(path)
	if err != nil || !slices.Equal(sc.Joined, []string{"g2", "g3"}) || !slices.Equal(sc.Goals(), []string{"g1", "g2", "g3"}) {
		t.Fatalf("Holder = %+v, %v; want joined [g2 g3]", sc, err)
	}
	data := readOwnLock(t, l)
	if n := strings.Count(data, "joined="); n != 2 {
		t.Fatalf("lock file has %d joined lines, want 2:\n%s", n, data)
	}
}

func TestJoinShrinkingContentTruncatesToLength(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	l, err := AcquireScoped(path, Scope{Goal: "g1"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	// Leave stale bytes past the content as a longer earlier file would.
	if _, err := l.f.WriteAt([]byte(strings.Repeat("x", 512)), 200); err != nil {
		t.Fatal(err)
	}
	if err := l.Join("g2"); err != nil {
		t.Fatal(err)
	}
	data := readOwnLock(t, l)
	want := fmt.Sprintf("%d\ngoal=g1\nrun=%s\nstarted=%s\njoined=g2\n", os.Getpid(), l.RunID(), l.sc.Started.Format(time.RFC3339))
	if data != want {
		t.Fatalf("lock file after Join = %q, want %q", data, want)
	}
}

func TestJoinOnReleasedLockFails(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	l, err := AcquireScoped(path, Scope{Goal: "g1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	if err := l.Join("g2"); err == nil {
		t.Fatal("Join on a released lock succeeded")
	}
}

func TestRunIDDiffersAcrossAcquires(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	l1, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	id1 := l1.RunID()
	if err := l1.Release(); err != nil {
		t.Fatal(err)
	}
	l2, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Release()
	if id1 == "" || l2.RunID() == "" || id1 == l2.RunID() {
		t.Fatalf("RunIDs = %q, %q; want two different non-empty IDs", id1, l2.RunID())
	}
	_, sc, _, err := Holder(path)
	if err != nil || sc.RunID != l2.RunID() {
		t.Fatalf("Holder RunID = %q, %v; want %q", sc.RunID, err, l2.RunID())
	}
}

func TestScopeCoversAndGoals(t *testing.T) {
	t.Parallel()
	every := Scope{}
	goal := Scope{Goal: "g1", Joined: []string{"g2"}}
	task := Scope{Task: "g1/a"}
	for _, tc := range []struct {
		sc   Scope
		goal string
		want bool
	}{
		{every, "g1", true},
		{every, "g9", true},
		{goal, "g1", true},
		{goal, "g2", true},
		{goal, "g9", false},
		{task, "g1", false},
		{task, "g9", false},
	} {
		if got := tc.sc.Covers(tc.goal); got != tc.want {
			t.Errorf("%+v.Covers(%q) = %v, want %v", tc.sc, tc.goal, got, tc.want)
		}
	}
	if g := goal.Goals(); !slices.Equal(g, []string{"g1", "g2"}) {
		t.Errorf("Goals = %v, want [g1 g2]", g)
	}
	if len(every.Goals()) != 0 || len(task.Goals()) != 0 {
		t.Errorf("Goals of every-goal/task scope = %v, %v; want empty", every.Goals(), task.Goals())
	}
}

// readOwnLock reads the lock file through l's descriptor: opening and closing the path in
// this process would drop the fcntl lock.
func readOwnLock(t *testing.T, l *Lock) string {
	t.Helper()
	st, err := l.f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, st.Size())
	if _, err := l.f.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	return string(buf)
}

func TestLockFileRecordsStartedAndLog(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	started := time.Date(2026, 12, 27, 10, 30, 0, 0, time.UTC)
	l, err := AcquireScoped(path, Scope{Goal: "g1", Log: "/tmp/mill/run.log", Started: started.In(time.FixedZone("X", 3600))})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	data := readOwnLock(t, l)
	want := fmt.Sprintf("%d\ngoal=g1\nrun=%s\nstarted=2026-12-27T10:30:00Z\nlog=/tmp/mill/run.log\n", os.Getpid(), l.RunID())
	if data != want {
		t.Fatalf("lock file = %q, want %q", data, want)
	}
	_, sc, held, err := Holder(path)
	if err != nil || !held || !sc.Started.Equal(started) || sc.Log != "/tmp/mill/run.log" {
		t.Fatalf("Holder = %+v, %v, %v; want started %v and log", sc, held, err, started)
	}
}

func TestLockFileStartedDefaultsToNowAndParsesFromOtherProcess(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	before := time.Now().Truncate(time.Second)
	cmd := startHolder(t, path, Scope{Goal: "g1"})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, sc, held, err := Holder(path)
	if err != nil || !held || pid != cmd.Process.Pid {
		t.Fatalf("Holder = %d, %+v, %v, %v; want held by %d", pid, sc, held, err, cmd.Process.Pid)
	}
	if sc.Started.Before(before) || sc.Started.Location() != time.UTC || sc.Log != "" {
		t.Fatalf("Holder scope %+v: want started at or after %v in UTC and no log", sc, before)
	}
	if !strings.Contains(string(data), "\nstarted="+sc.Started.Format(time.RFC3339)+"\n") || strings.Contains(string(data), "log=") {
		t.Fatalf("lock file = %q, want a started line and no log line", data)
	}
}

func TestReleaseLeavesEmptyLockFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	l, err := AcquireScoped(path, Scope{Goal: "g1", Log: "/tmp/run.log"})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Join("g2"); err != nil {
		t.Fatal(err)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("lock file after Release: %v; want it to exist", err)
	}
	if len(data) != 0 {
		t.Fatalf("lock file after Release = %q, want empty", data)
	}
}

func TestDeadReportsUnlockedFileWithContent(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	content := "4242\ngoal=g1\nrun=4242-17\nstarted=2026-12-27T08:00:00Z\nlog=/var/log/mill/run.log\njoined=g2\njoined=g3\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2026, 12, 27, 9, 15, 0, 0, time.UTC)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	dr, dead, err := Dead(path)
	if err != nil || !dead {
		t.Fatalf("Dead = %+v, %v, %v; want dead", dr, dead, err)
	}
	want := DeadRun{
		PID: 4242,
		Scope: Scope{
			Goal:    "g1",
			Joined:  []string{"g2", "g3"},
			RunID:   "4242-17",
			Started: time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC),
			Log:     "/var/log/mill/run.log",
		},
		LastWrite: mtime,
	}
	if dr.PID != want.PID || !reflect.DeepEqual(dr.Scope, want.Scope) || !dr.LastWrite.Equal(want.LastWrite) {
		t.Fatalf("Dead = %+v, want %+v", dr, want)
	}
}

func TestDeadFalseForMissingEmptyHeldAndReleased(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if dr, dead, err := Dead(filepath.Join(dir, "missing.lock")); err != nil || dead {
		t.Fatalf("Dead(missing) = %+v, %v, %v; want not dead", dr, dead, err)
	}
	empty := filepath.Join(dir, "empty.lock")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if dr, dead, err := Dead(empty); err != nil || dead {
		t.Fatalf("Dead(empty) = %+v, %v, %v; want not dead", dr, dead, err)
	}
	path := filepath.Join(dir, "run.lock")
	l, err := AcquireScoped(path, Scope{Goal: "g1"})
	if err != nil {
		t.Fatal(err)
	}
	if dr, dead, err := Dead(path); err != nil || dead {
		t.Fatalf("Dead(held by this process) = %+v, %v, %v; want not dead", dr, dead, err)
	}
	// Dead did not open and close the file: another process still sees the lock held.
	cmd := exec.Command(os.Args[0], "-test.timeout=0", "-test.run=^TestHelperHoldLock$")
	cmd.Env = append(os.Environ(), "RUNLOCK_TEST_PATH="+path)
	if out, err := cmd.Output(); err == nil || !strings.Contains(string(out), "ERR") {
		t.Fatalf("child Acquire after Dead = %q, %v; want failure, the lock was dropped", out, err)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	if dr, dead, err := Dead(path); err != nil || dead {
		t.Fatalf("Dead(released) = %+v, %v, %v; want not dead", dr, dead, err)
	}
}

func TestDeadFalseWhileOtherProcessHolds(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "run.lock")
	startHolder(t, path, Scope{Goal: "g1"})
	if dr, dead, err := Dead(path); err != nil || dead {
		t.Fatalf("Dead(held by child) = %+v, %v, %v; want not dead", dr, dead, err)
	}
}

func TestDeadErrorsOnUnreadableOrMalformedFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "plain")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, dead, err := Dead(filepath.Join(file, "run.lock")); err == nil || dead {
		t.Fatalf("Dead(unreadable) = %v, %v; want an error", dead, err)
	}
	bad := filepath.Join(dir, "bad.lock")
	if err := os.WriteFile(bad, []byte("not-a-pid\ngoal=g1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, dead, err := Dead(bad); err == nil || dead {
		t.Fatalf("Dead(malformed) = %v, %v; want an error", dead, err)
	}
}

func TestMarkStaleRecordsReasonAndKeepsJoinedGoals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.lock")
	l, err := AcquireScoped(path, Scope{Goal: "g1", Log: "/tmp/run.log"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if err := l.MarkStale("old\nbinary"); err != nil {
		t.Fatal(err)
	}
	if err := l.Join("g2"); err != nil {
		t.Fatal(err)
	}
	_, sc, ok, err := Holder(path)
	if err != nil || !ok {
		t.Fatalf("Holder: ok=%v err=%v", ok, err)
	}
	if sc.Stale != "old binary" || !reflect.DeepEqual(sc.Joined, []string{"g2"}) {
		t.Fatalf("registry scope = %+v", sc)
	}
	if err := l.MarkStale("r"); err != nil {
		t.Fatal(err)
	}
	if _, sc, _, _ := Holder(path); sc.Stale != "r" || !reflect.DeepEqual(sc.Joined, []string{"g2"}) {
		t.Fatalf("second mark scope = %+v", sc)
	}
	if _, held, err := Held(path); err != nil || !held {
		t.Fatalf("lock not held after MarkStale: held=%v err=%v", held, err)
	}
	// Reading the file closes a descriptor and drops the fcntl lock, so do it last.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"goal=g1", "run=" + l.RunID(), "log=/tmp/run.log", "joined=g2", "stale=r"}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if lines[0] != strconv.Itoa(os.Getpid()) {
		t.Fatalf("first line = %q", lines[0])
	}
	var got []string
	for _, ln := range lines[1:] {
		if !strings.HasPrefix(ln, "started=") {
			got = append(got, ln)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("file lines = %q, want %q", got, want)
	}
	sc2, err := parseScope(string(data))
	if err != nil || sc2.Stale != "r" {
		t.Fatalf("parse from file: %+v %v", sc2, err)
	}
}

func TestMarkStaleOnReleasedOrNilLockFails(t *testing.T) {
	l, err := Acquire(filepath.Join(t.TempDir(), "run.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	for name, lk := range map[string]*Lock{"released": l, "nil": nil} {
		err := lk.MarkStale("r")
		if err == nil || !strings.Contains(err.Error(), "start a run first") {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
}

func TestDeadReadsStaleMark(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.lock")
	body := "4242\ngoal=g1\nrun=4242-1\njoined=g2\nstale=binary changed\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	d, ok, err := Dead(path)
	if err != nil || !ok {
		t.Fatalf("Dead: ok=%v err=%v", ok, err)
	}
	if d.Scope.Stale != "binary changed" || !slices.Equal(d.Scope.Joined, []string{"g2"}) {
		t.Fatalf("scope = %+v", d.Scope)
	}
}
