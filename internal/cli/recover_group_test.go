package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

// rgRunningAttempt returns a task repo whose task file is tf, its open store, and the id of
// a running attempt 2 (implementer) of its task "hello", as a killed mill leaves them.
func rgRunningAttempt(t *testing.T) (string, string, *store.Store, int64) {
	t.Helper()
	root, tf := taskRepo(t, passScript, 3)
	ctx := context.Background()
	s := openTestStore(t, root)
	spec, err := taskspec.Load(tf)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTask(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, "hello", store.TaskRunning, store.PhaseImplement, ""); err != nil {
		t.Fatal(err)
	}
	id, err := s.StartAttempt(ctx, "hello", 2, "implementer")
	if err != nil {
		t.Fatal(err)
	}
	return root, tf, s, id
}

// rgStartSleeper starts /bin/sleep as the leader of a new process group through the
// pgrun helper and returns its pid (the group id) and a channel closed once it has exited.
// It waits until the helper has exec'd sleep.
func rgStartSleeper(t *testing.T) (int, chan struct{}) {
	t.Helper()
	argv := append(testenv.PgrunArgv(), "/bin/sleep", rcvSleepSeconds)
	cmd := exec.Command(argv[0], argv[1:]...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	t.Cleanup(func() { syscall.Kill(-pid, syscall.SIGKILL); <-done })
	testenv.EventuallyUntil(t, fmt.Sprintf("process %d to appear as sleep in its own group", pid), func() bool {
		found, err := host.GroupProcesses([]int{pid}, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(found, func(l host.Leftover) bool { return l.PID == pid && l.Command == "sleep" })
	}, testenv.End{What: fmt.Sprintf("process %d exited", pid), C: done})
	return pid, done
}

// rcvStarted returns when process pid of group pgid started, as recovery reads it. Tests
// record an attempt's group relative to it, so whether the process falls inside the
// attempt's window does not depend on how long the setup took.
func rcvStarted(t *testing.T, pgid, pid int) time.Time {
	t.Helper()
	procs, err := host.ListGroupProcesses([]int{pgid})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range procs {
		if p.PID == pid {
			return p.Start
		}
	}
	t.Fatalf("process %d is not listed in group %d: %+v", pid, pgid, procs)
	return time.Time{}
}

// rgLeftoverEvent is the data of a leftover_killed event.
type rgLeftoverEvent struct {
	N        int      `json:"n"`
	Role     string   `json:"role"`
	PIDs     []int    `json:"pids"`
	Commands []string `json:"commands"`
	Found    []string `json:"found"`
}

// rgLeftoverEvents returns the data of the leftover_killed events recorded for task hello.
func rgLeftoverEvents(t *testing.T, s *store.Store) []rgLeftoverEvent {
	t.Helper()
	events, err := s.Events(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []rgLeftoverEvent
	for _, e := range events {
		if e.Kind != "leftover_killed" {
			continue
		}
		if e.TaskID != "hello" {
			t.Fatalf("leftover_killed event for task %q, want hello: %s", e.TaskID, e.Data)
		}
		var data rgLeftoverEvent
		if err := json.Unmarshal(e.Data, &data); err != nil {
			t.Fatal(err)
		}
		out = append(out, data)
	}
	return out
}

// rgWaitExited waits until done is closed: the process what has exited.
func rgWaitExited(t *testing.T, done chan struct{}, what string) {
	t.Helper()
	testenv.Receive(t, what+" to exit", done)
}

func TestRecoveryLeavesAnUnrelatedProcessInARecordedGroupRunning(t *testing.T) {
	t.Parallel()
	root, tf, s, id := rgRunningAttempt(t)
	ctx := context.Background()
	if err := s.SetAttemptMarker(ctx, id, host.NewMarker("rg", t.Name())); err != nil {
		t.Fatal(err)
	}
	// The recorded group id was recycled by a process without the attempt's marker that
	// started inside the attempt's window: only the marker can tell it is not the attempt's.
	pid, done := rgStartSleeper(t)
	if err := s.AddAttemptGroup(ctx, id, pid, rcvStarted(t, pid, pid)); err != nil {
		t.Fatal(err)
	}

	r := groupBRun(t, root, "task", "run", "--file", tf, "--retry")
	if r.code != ExitOK || !strings.Contains(r.stdout, "recovered 1 interrupted task") {
		t.Fatalf("run: %+v", r)
	}
	select {
	case <-done:
		t.Fatal("unrelated process in a recycled recorded group was killed")
	default:
	}
	if !rgAlive(t, pid, pid) {
		t.Fatal("unrelated process in a recycled recorded group is gone")
	}
	if strings.Contains(r.stdout, "leftover process") {
		t.Fatalf("output = %q, want no leftover processes reported", r.stdout)
	}
	if events := rgLeftoverEvents(t, s); len(events) != 0 {
		t.Fatalf("leftover_killed events = %+v, want none", events)
	}
}

func TestRecoveryKillsAMarkedLeftoverInARecordedGroup(t *testing.T) {
	t.Parallel()
	root, tf, s, id := rgRunningAttempt(t)
	ctx := context.Background()
	marker := host.NewMarker("rg", t.Name())
	if err := s.SetAttemptMarker(ctx, id, marker); err != nil {
		t.Fatal(err)
	}
	marked, markedDone := rlStartMarked(t, rlSleepBin(t), marker)
	unrelated, unrelatedDone := rgStartSleeper(t)
	// Both groups are recorded, each when its process started, as a worker's group watch
	// does; only the marked process is the attempt's.
	for _, pgid := range []int{marked, unrelated} {
		if err := s.AddAttemptGroup(ctx, id, pgid, rcvStarted(t, pgid, pgid)); err != nil {
			t.Fatal(err)
		}
	}

	r := groupBRun(t, root, "task", "run", "--file", tf, "--retry")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	rgWaitExited(t, markedDone, "process carrying the attempt's marker")
	select {
	case <-unrelatedDone:
		t.Fatal("unrelated process in a recycled recorded group was killed")
	default:
	}

	want := "hello a2: killed 1 leftover process(es) started by the attempt: sleep\n"
	if strings.Count(r.stdout, "leftover process(es) started by the attempt") != 1 || !strings.Contains(r.stdout, want) {
		t.Fatalf("output = %q, want one line %q", r.stdout, want)
	}
	events := rgLeftoverEvents(t, s)
	wantEvent := rgLeftoverEvent{N: 2, Role: "implementer", PIDs: []int{marked}, Commands: []string{"sleep"}, Found: []string{"marker"}}
	if len(events) != 1 || !rgEventEqual(events[0], wantEvent) {
		t.Fatalf("leftover_killed events = %+v, want one %+v", events, wantEvent)
	}
}

func TestRecoveryWithoutMarkerKillsNoGroupProcess(t *testing.T) {
	t.Parallel()
	root, tf, s, id := rgRunningAttempt(t)
	// No marker and no pid are recorded: the recorded group alone does not prove its
	// processes are the attempt's.
	pid, done := rgStartSleeper(t)
	if err := s.AddAttemptGroup(context.Background(), id, pid, rcvStarted(t, pid, pid)); err != nil {
		t.Fatal(err)
	}

	r := groupBRun(t, root, "task", "run", "--file", tf, "--retry")
	if r.code != ExitOK || !strings.Contains(r.stdout, "recovered 1 interrupted task") {
		t.Fatalf("run: %+v", r)
	}
	select {
	case <-done:
		t.Fatal("process in the recorded group of an attempt without a marker was killed")
	default:
	}
	if strings.Contains(r.stdout, "leftover process") {
		t.Fatalf("output = %q, want no leftover processes reported", r.stdout)
	}
	if events := rgLeftoverEvents(t, s); len(events) != 0 {
		t.Fatalf("leftover_killed events = %+v, want none", events)
	}
}

func TestRecoveryWithoutMarkerOrGroupsReportsNoLeftovers(t *testing.T) {
	t.Parallel()
	root, tf, s, _ := rgRunningAttempt(t)
	_, otherDone := rgStartSleeper(t)

	r := groupBRun(t, root, "task", "run", "--file", tf, "--retry")
	if r.code != ExitOK || !strings.Contains(r.stdout, "recovered 1 interrupted task") {
		t.Fatalf("run: %+v", r)
	}
	if strings.Contains(r.stdout, "leftover process") {
		t.Fatalf("output = %q, want no leftover processes reported", r.stdout)
	}
	select {
	case <-otherDone:
		t.Fatal("process in an unrelated group was killed")
	default:
	}
	if events := rgLeftoverEvents(t, s); len(events) != 0 {
		t.Fatalf("leftover_killed events = %+v, want none", events)
	}
}

func rgEventEqual(a, b rgLeftoverEvent) bool {
	return a.N == b.N && a.Role == b.Role && slices.Equal(a.PIDs, b.PIDs) &&
		slices.Equal(a.Commands, b.Commands) && slices.Equal(a.Found, b.Found)
}

// rgStartOrphanedSleeper starts a shell as the leader of a new process group through the
// pgrun helper; the shell starts /bin/sleep in the background and exits. It returns the
// group id and the sleeper's pid once the shell is gone and only the sleeper is left.
// With a marker, the sleeper is the test binary's sleep (bin) with marker in its
// environment, as a leftover of the attempt carries it.
func rgStartOrphanedSleeper(t *testing.T, bin, marker string) (int, int) {
	t.Helper()
	if bin == "" {
		bin = "/bin/sleep"
	}
	argv := append(testenv.PgrunArgv(), "/bin/sh", "-c", bin+" "+rcvSleepSeconds+" & exit 0")
	cmd := exec.Command(argv[0], argv[1:]...)
	if marker != "" {
		cmd.Env = host.WithMarker([]string{"PATH=" + os.Getenv("PATH"), rlSleepEnv + "=1"}, marker)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() { syscall.Kill(-pgid, syscall.SIGKILL) })
	if err := cmd.Wait(); err != nil {
		t.Fatalf("shell starting the sleeper: %v", err)
	}
	// The background child may still be named sh until it has exec'd sleep, so poll.
	var child int
	testenv.Eventually(t, fmt.Sprintf("group %d to hold only the background sleep", pgid), func() bool {
		found, err := host.GroupProcesses([]int{pgid}, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if len(found) == 1 && found[0].Command == "sleep" && found[0].PID != pgid {
			child = found[0].PID
			return true
		}
		return false
	})
	return pgid, child
}

// rgAlive reports whether pid is still listed in group pgid.
func rgAlive(t *testing.T, pgid, pid int) bool {
	t.Helper()
	found, err := host.GroupProcesses([]int{pgid}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(found, func(l host.Leftover) bool { return l.PID == pid })
}

func TestRecoveryLeavesARecordedGroupAloneWhenItsLeaderStartedAfterTheAttempt(t *testing.T) {
	t.Parallel()
	root, tf, s, id := rgRunningAttempt(t)
	// The attempt's window (since + the 30m attempt timeout + grace) ended long before the
	// sleeper started: its group id was reused by a process the attempt never started.
	pid, done := rgStartSleeper(t)
	since := rcvStarted(t, pid, pid).Add(-2 * time.Hour)
	if err := s.AddAttemptGroup(context.Background(), id, pid, since); err != nil {
		t.Fatal(err)
	}

	r := groupBRun(t, root, "task", "run", "--file", tf, "--retry")
	if r.code != ExitOK || !strings.Contains(r.stdout, "recovered 1 interrupted task") {
		t.Fatalf("run: %+v", r)
	}
	select {
	case <-done:
		t.Fatal("leader of a reused group was killed")
	default:
	}
	if strings.Contains(r.stdout, "leftover process") {
		t.Fatalf("output = %q, want no leftover processes reported", r.stdout)
	}
	if events := rgLeftoverEvents(t, s); len(events) != 0 {
		t.Fatalf("leftover_killed events = %+v, want none", events)
	}
}

func TestRecoveryLeavesAProcessInARecordedGroupAloneWhenItStartedAfterTheAttempt(t *testing.T) {
	t.Parallel()
	root, tf, s, id := rgRunningAttempt(t)
	// The group's leader is gone, so only the member's own start time can tell.
	pgid, pid := rgStartOrphanedSleeper(t, "", "")
	since := rcvStarted(t, pgid, pid).Add(-2 * time.Hour)
	if err := s.AddAttemptGroup(context.Background(), id, pgid, since); err != nil {
		t.Fatal(err)
	}

	r := groupBRun(t, root, "task", "run", "--file", tf, "--retry")
	if r.code != ExitOK || !strings.Contains(r.stdout, "recovered 1 interrupted task") {
		t.Fatalf("run: %+v", r)
	}
	if !rgAlive(t, pgid, pid) {
		t.Fatal("process that started after the attempt's window was killed")
	}
	if strings.Contains(r.stdout, "leftover process") {
		t.Fatalf("output = %q, want no leftover processes reported", r.stdout)
	}
	if events := rgLeftoverEvents(t, s); len(events) != 0 {
		t.Fatalf("leftover_killed events = %+v, want none", events)
	}
}

func TestRecoveryKillsAMarkedOrphanedProcessInARecordedGroupWithinTheAttempt(t *testing.T) {
	t.Parallel()
	root, tf, s, id := rgRunningAttempt(t)
	ctx := context.Background()
	marker := host.NewMarker("rg", t.Name())
	if err := s.SetAttemptMarker(ctx, id, marker); err != nil {
		t.Fatal(err)
	}
	pgid, pid := rgStartOrphanedSleeper(t, rlSleepBin(t), marker)
	// The attempt recorded the group when the member started, as a worker's group watch does.
	since := rcvStarted(t, pgid, pid)
	if err := s.AddAttemptGroup(ctx, id, pgid, since); err != nil {
		t.Fatal(err)
	}

	r := groupBRun(t, root, "task", "run", "--file", tf, "--retry")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	want := "hello a2: killed 1 leftover process(es) started by the attempt: sleep\n"
	if !strings.Contains(r.stdout, want) {
		t.Fatalf("output = %q, want %q", r.stdout, want)
	}
	testenv.Eventually(t, "the process in the attempt's recorded group to be gone", func() bool {
		return !rgAlive(t, pgid, pid)
	})
}
