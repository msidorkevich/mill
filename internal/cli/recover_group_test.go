package cli

import (
	"context"
	"encoding/json"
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

// rgStartSleeper starts /bin/sleep 300 as the leader of a new process group through the
// pgrun helper and returns its pid (the group id) and a channel closed once it has exited.
// It waits until the helper has exec'd sleep.
func rgStartSleeper(t *testing.T) (int, chan struct{}) {
	t.Helper()
	argv := append(testenv.PgrunArgv(), "/bin/sleep", "300")
	cmd := exec.Command(argv[0], argv[1:]...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	t.Cleanup(func() { syscall.Kill(-pid, syscall.SIGKILL); <-done })
	deadline := time.Now().Add(3 * time.Minute)
	for {
		found, err := host.GroupProcesses([]int{pid}, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(found, func(l host.Leftover) bool { return l.PID == pid && l.Command == "sleep" }) {
			return pid, done
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d never appeared as sleep in its own group: %v", pid, found)
		}
		time.Sleep(10 * time.Millisecond)
	}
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

// rgWaitExited fails the test unless done is closed within a few seconds.
func rgWaitExited(t *testing.T, done chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Minute):
		t.Fatalf("%s still running", what)
	}
}

func TestRecoveryKillsProcessesInADeadAttemptsRecordedGroups(t *testing.T) {
	t.Parallel()
	root, tf, s, id := rgRunningAttempt(t)
	// Whole seconds are recorded: go back far enough that the sleeper starts after it.
	since := time.Now().Add(-2 * time.Second)
	pid, done := rgStartSleeper(t)
	_, otherDone := rgStartSleeper(t)
	// No marker and no pid are recorded: only the group identifies the attempt's processes.
	if err := s.AddAttemptGroup(context.Background(), id, pid, since); err != nil {
		t.Fatal(err)
	}

	r := groupBRun(t, root, "task", "run", "--file", tf, "--retry")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	rgWaitExited(t, done, "process in the attempt's recorded group")
	select {
	case <-otherDone:
		t.Fatal("process in an unrelated group was killed")
	default:
	}

	want := "hello a2: killed 1 leftover process(es) started by the attempt: sleep\n"
	if strings.Count(r.stdout, "leftover process(es) started by the attempt") != 1 || !strings.Contains(r.stdout, want) {
		t.Fatalf("output = %q, want one line %q", r.stdout, want)
	}
	events := rgLeftoverEvents(t, s)
	wantEvent := rgLeftoverEvent{N: 2, Role: "implementer", PIDs: []int{pid}, Commands: []string{"sleep"}, Found: []string{"group"}}
	if len(events) != 1 || !rgEventEqual(events[0], wantEvent) {
		t.Fatalf("leftover_killed events = %+v, want one %+v", events, wantEvent)
	}
}

func TestRecoveryMergesMarkedAndGroupLeftoversIntoOneReport(t *testing.T) {
	t.Parallel()
	root, tf, s, id := rgRunningAttempt(t)
	ctx := context.Background()
	marker := host.NewMarker("rg", t.Name())
	if err := s.SetAttemptMarker(ctx, id, marker); err != nil {
		t.Fatal(err)
	}
	since := time.Now().Add(-2 * time.Second)
	marked, markedDone := rlStartMarked(t, rlSleepBin(t), marker)
	grouped, groupedDone := rgStartSleeper(t)
	// The marked process's group is recorded too: it is reported once, as found by marker.
	for _, pgid := range []int{marked, grouped} {
		if err := s.AddAttemptGroup(ctx, id, pgid, since); err != nil {
			t.Fatal(err)
		}
	}

	r := groupBRun(t, root, "task", "run", "--file", tf, "--retry")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	rgWaitExited(t, markedDone, "process carrying the attempt's marker")
	rgWaitExited(t, groupedDone, "process in the attempt's recorded group")

	want := "hello a2: killed 2 leftover process(es) started by the attempt: sleep\n"
	if strings.Count(r.stdout, "leftover process(es) started by the attempt") != 1 || !strings.Contains(r.stdout, want) {
		t.Fatalf("output = %q, want one line %q", r.stdout, want)
	}
	events := rgLeftoverEvents(t, s)
	wantEvent := rgLeftoverEvent{N: 2, Role: "implementer", PIDs: []int{marked, grouped},
		Commands: []string{"sleep", "sleep"}, Found: []string{"marker", "group"}}
	if len(events) != 1 || !rgEventEqual(events[0], wantEvent) {
		t.Fatalf("leftover_killed events = %+v, want one %+v", events, wantEvent)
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
// pgrun helper; the shell starts /bin/sleep 300 in the background and exits. It returns the
// group id and the sleeper's pid once the shell is gone and only the sleeper is left.
func rgStartOrphanedSleeper(t *testing.T) (int, int) {
	t.Helper()
	argv := append(testenv.PgrunArgv(), "/bin/sh", "-c", "/bin/sleep 300 & exit 0")
	cmd := exec.Command(argv[0], argv[1:]...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() { syscall.Kill(-pgid, syscall.SIGKILL) })
	if err := cmd.Wait(); err != nil {
		t.Fatalf("shell starting the sleeper: %v", err)
	}
	// The background child may still be named sh until it has exec'd sleep, so poll.
	deadline := time.Now().Add(2 * time.Minute)
	for {
		found, err := host.GroupProcesses([]int{pgid}, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if len(found) == 1 && found[0].Command == "sleep" && found[0].PID != pgid {
			return pgid, found[0].PID
		}
		if time.Now().After(deadline) {
			t.Fatalf("group %d = %v, want only the background sleep", pgid, found)
		}
		time.Sleep(5 * time.Millisecond)
	}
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
	since := time.Now().Add(-2 * time.Hour)
	pid, done := rgStartSleeper(t)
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
	since := time.Now().Add(-2 * time.Hour)
	// The group's leader is gone, so only the member's own start time can tell.
	pgid, pid := rgStartOrphanedSleeper(t)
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

func TestRecoveryKillsAnOrphanedProcessInARecordedGroupWithinTheAttempt(t *testing.T) {
	t.Parallel()
	root, tf, s, id := rgRunningAttempt(t)
	since := time.Now().Add(-2 * time.Second)
	pgid, pid := rgStartOrphanedSleeper(t)
	if err := s.AddAttemptGroup(context.Background(), id, pgid, since); err != nil {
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
	deadline := time.Now().Add(3 * time.Minute)
	for rgAlive(t, pgid, pid) {
		if time.Now().After(deadline) {
			t.Fatal("process in the attempt's recorded group still running")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
