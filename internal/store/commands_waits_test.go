package store

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

var cwAt = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

const cwExecutor = "waiting for the executor to take it"

// cwCommands renders every row of the commands table.
func cwCommands(t *testing.T, s *Store) string {
	t.Helper()
	return cqRows(t, s, `SELECT * FROM commands ORDER BY id`, "commands")
}

// cwWaits calls QueuedCommandWaits and checks that it left the command rows unchanged.
func cwWaits(t *testing.T, s *Store, maxGates int) map[int64]string {
	t.Helper()
	before := cwCommands(t, s)
	waits, err := s.QueuedCommandWaits(context.Background(), maxGates)
	if err != nil {
		t.Fatalf("QueuedCommandWaits(%d): %v", maxGates, err)
	}
	if after := cwCommands(t, s); after != before {
		t.Errorf("QueuedCommandWaits changed the commands:\nbefore %s\nafter %s", before, after)
	}
	return waits
}

// cwClaim gives task a claim of a process running command with pid.
func cwClaim(t *testing.T, s *Store, task, command string, pid int) {
	t.Helper()
	if err := s.ClaimTasks(context.Background(), Claimer{Owner: task + "-claimer", PID: pid, Command: command}, []string{task}); err != nil {
		t.Fatal(err)
	}
}

// cwGateSlots adds n held gate slots.
func cwGateSlots(t *testing.T, s *Store, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := s.DB().Exec(`INSERT INTO gate_slots (task_id, attempt, pid, acquired_at) VALUES (?, 1, ?, ?)`,
			"slot", 9000+i, cwAt.Format(timeLayout)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestQueuedCommandWaitsTaskRunsAnotherCommand(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a")
	running, _ := kwQueue(t, s, CommandCIFix, "a", cwAt)
	kwStart(t, s, running, "owner-1", cwAt)
	queued, _ := kwQueue(t, s, CommandRetryHeld, "a", cwAt.Add(time.Minute))
	// A claim on the task is a later reason: the running command comes first.
	cwClaim(t, s, "a", "run", 4242)
	want := map[int64]string{queued: "its task runs another command (ci-fix " + strconv.FormatInt(running, 10) + ")"}
	if got := cwWaits(t, s, 2); !reflect.DeepEqual(got, want) {
		t.Errorf("waits = %v, want %v (no entry for the running command)", got, want)
	}
}

func TestQueuedCommandWaitsKeeperGateInputNotReady(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "p", "c")
	// c depends on p; written directly, as only goal tasks get dependencies through the API.
	if _, err := s.DB().Exec(`INSERT INTO deps (task_id, depends_on) VALUES ('c', 'p')`); err != nil {
		t.Fatal(err)
	}
	parentCmd, _ := kwQueue(t, s, CommandCIFix, "p", cwAt)
	gate, _ := kwQueue(t, s, CommandKeeperGate, "c", cwAt.Add(time.Minute))
	cwClaim(t, s, "c", "run", 4242) // a later reason
	want := map[int64]string{
		parentCmd: cwExecutor,
		gate:      "its input is not ready: p has a ci-fix command queued",
	}
	if got := cwWaits(t, s, 2); !reflect.DeepEqual(got, want) {
		t.Errorf("waits = %v, want %v", got, want)
	}

	kwStart(t, s, parentCmd, "owner-1", cwAt)
	want = map[int64]string{gate: "its input is not ready: p has a ci-fix command running"}
	if got := cwWaits(t, s, 2); !reflect.DeepEqual(got, want) {
		t.Errorf("after the parent's command starts: waits = %v, want %v", got, want)
	}
}

func TestQueuedCommandWaitsTaskClaimed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a", "b", "c")
	fix, _ := kwQueue(t, s, CommandCIFix, "a", cwAt)
	held, _ := kwQueue(t, s, CommandRetryHeld, "b", cwAt)
	kg, _ := kwQueue(t, s, CommandKeeperGate, "c", cwAt)
	gate, _, err := s.QueueCommand(ctx, QueueSpec{Kind: CommandGate, TaskID: "a", Key: "gate a"}, cwAt)
	if err != nil {
		t.Fatal(err)
	}
	cwClaim(t, s, "a", "run", 4242)
	cwClaim(t, s, "b", "keeper", 4343)
	cwClaim(t, s, "c", "run", 4444)
	want := map[int64]string{
		fix:  "its task is claimed by run (pid 4242)",
		held: "its task is claimed by keeper (pid 4343)",
		kg:   "its task is claimed by run (pid 4444)",
		gate: cwExecutor, // a gate command takes no task claim
	}
	if got := cwWaits(t, s, 2); !reflect.DeepEqual(got, want) {
		t.Errorf("waits = %v, want %v", got, want)
	}
}

func TestQueuedCommandWaitsGateSlotClassFull(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a")
	gate, _, err := s.QueueCommand(ctx, QueueSpec{Kind: CommandGate}, cwAt)
	if err != nil {
		t.Fatal(err)
	}
	fix, _ := kwQueue(t, s, CommandCIFix, "a", cwAt)
	cwGateSlots(t, s, 1)
	want := map[int64]string{gate: cwExecutor, fix: cwExecutor}
	if got := cwWaits(t, s, 2); !reflect.DeepEqual(got, want) {
		t.Errorf("1 of 2 slots held: waits = %v, want %v", got, want)
	}
	cwGateSlots(t, s, 1)
	want = map[int64]string{gate: "its slot class is full (gates 2 of 2)", fix: cwExecutor}
	if got := cwWaits(t, s, 2); !reflect.DeepEqual(got, want) {
		t.Errorf("2 of 2 slots held: waits = %v, want %v", got, want)
	}
	want = map[int64]string{gate: "its slot class is full (gates 2 of 1)", fix: cwExecutor}
	if got := cwWaits(t, s, 1); !reflect.DeepEqual(got, want) {
		t.Errorf("2 slots held, max 1: waits = %v, want %v", got, want)
	}
}

func TestQueuedCommandWaitsOtherwiseWaitsForTheExecutor(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a", "b")
	fix, _ := kwQueue(t, s, CommandCIFix, "a", cwAt)
	kg, _ := kwQueue(t, s, CommandKeeperGate, "b", cwAt)
	want := map[int64]string{fix: cwExecutor, kg: cwExecutor}
	if got := cwWaits(t, s, 1); !reflect.DeepEqual(got, want) {
		t.Errorf("waits = %v, want %v", got, want)
	}
}

func TestQueuedCommandWaitsListsOnlyTheStoresRepository(t *testing.T) {
	t.Parallel()
	st := repoScopeSetup(t, nil)
	a, _ := kwQueue(t, st.a, CommandCIFix, "a-pending", cwAt)
	b, _ := kwQueue(t, st.b, CommandCIFix, "b-pending", cwAt)
	if got, want := cwWaits(t, st.a, 1), map[int64]string{a: cwExecutor}; !reflect.DeepEqual(got, want) {
		t.Errorf("store of A: waits = %v, want %v", got, want)
	}
	if got, want := cwWaits(t, st.all, 1), map[int64]string{a: cwExecutor, b: cwExecutor}; !reflect.DeepEqual(got, want) {
		t.Errorf("unscoped store: waits = %v, want %v", got, want)
	}
}

func TestQueuedCommandWaitsRefusesAGateLimitBelowOne(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil)
	for _, max := range []int{0, -1} {
		_, err := s.QueuedCommandWaits(context.Background(), max)
		if err == nil || !strings.Contains(err.Error(), "max_parallel_gates") {
			t.Errorf("QueuedCommandWaits(%d) = %v; want an error naming max_parallel_gates", max, err)
		}
	}
}
