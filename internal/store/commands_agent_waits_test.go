package store

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// sawWaits reads the queued waits with the limits maxAgents and 2 gates.
func sawWaits(t *testing.T, s *Store, maxAgents int) map[int64]string {
	t.Helper()
	waits, err := s.QueuedCommandWaits(context.Background(), maxAgents, 2)
	if err != nil {
		t.Fatalf("QueuedCommandWaits(%d, 2): %v", maxAgents, err)
	}
	return waits
}

// sawSet records note on the command id.
func sawSet(t *testing.T, s *Store, id int64, note string) {
	t.Helper()
	if err := s.SetQueuedWait(context.Background(), id, note); err != nil {
		t.Fatalf("SetQueuedWait(%d, %q): %v", id, note, err)
	}
}

// sawNote returns the stored waiting note of the command id.
func sawNote(t *testing.T, s *Store, id int64) string {
	t.Helper()
	c, err := s.CommandByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return c.Waiting
}

func TestQueuedAgentWaitsForAFullSlotClass(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a", "b", "c")
	first, _ := kwQueue(t, s, CommandAgent, "a", cwAt)
	kwStart(t, s, first, "owner-1", cwAt)
	queued, _ := kwQueue(t, s, CommandAgent, "c", cwAt)
	if got, want := sawWaits(t, s, 2), map[int64]string{queued: cwExecutor}; !reflect.DeepEqual(got, want) {
		t.Errorf("1 of 2 agents running: waits = %v, want %v", got, want)
	}
	second, _ := kwQueue(t, s, CommandAgent, "b", cwAt)
	kwStart(t, s, second, "owner-2", cwAt)
	if got, want := sawWaits(t, s, 2), map[int64]string{queued: "its slot class is full (agents 2 of 2)"}; !reflect.DeepEqual(got, want) {
		t.Errorf("2 of 2 agents running: waits = %v, want %v", got, want)
	}
}

func TestQueuedAgentWaitsCountsOnlyTheStoresRepository(t *testing.T) {
	t.Parallel()
	st := repoScopeSetup(t, nil)
	other, _ := kwQueue(t, st.b, CommandAgent, "b-pending", cwAt)
	kwStart(t, st.b, other, "owner-1", cwAt)
	queued, _ := kwQueue(t, st.a, CommandAgent, "a-pending", cwAt)
	if got, want := sawWaits(t, st.a, 1), map[int64]string{queued: cwExecutor}; !reflect.DeepEqual(got, want) {
		t.Errorf("waits = %v, want %v", got, want)
	}
}

func TestQueuedAgentWaitsReportsTheRecordedNoteUntilClaimed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a", "b")
	running, _ := kwQueue(t, s, CommandAgent, "a", cwAt)
	kwStart(t, s, running, "owner-1", cwAt)
	queued, _ := kwQueue(t, s, CommandAgent, "b", cwAt)
	note := InFlightFullWait(3, 3)
	if want := "its slot class is full (max_in_flight 3 of 3)"; note != want {
		t.Errorf("InFlightFullWait(3, 3) = %q, want %q", note, want)
	}
	sawSet(t, s, queued, note)
	// The note comes before the full agent slot class.
	if got, want := sawWaits(t, s, 1), map[int64]string{queued: note}; !reflect.DeepEqual(got, want) {
		t.Errorf("waits = %v, want %v", got, want)
	}
	sawSet(t, s, queued, "")
	if got, want := sawWaits(t, s, 1), map[int64]string{queued: AgentsFullWait(1, 1)}; !reflect.DeepEqual(got, want) {
		t.Errorf("note cleared: waits = %v, want %v", got, want)
	}
	sawSet(t, s, queued, note)
	c, ok, err := s.ClaimCommand(ctx, Claimer{Owner: "owner-2", PID: 2}, cwAt.Add(time.Minute), ClaimFilter{Kinds: []string{CommandAgent}})
	if err != nil || !ok || c.ID != queued {
		t.Fatalf("ClaimCommand = %d, %v, %v; want command %d", c.ID, ok, err, queued)
	}
	if got := sawNote(t, s, queued); got != "" {
		t.Errorf("note after the claim = %q, want none", got)
	}
}

func TestQueuedAgentWaitsNoteIsNotSetOnceNotQueued(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a")
	id, _ := kwQueue(t, s, CommandAgent, "a", cwAt)
	kwStart(t, s, id, "owner-1", cwAt)
	before := cwCommands(t, s)
	sawSet(t, s, id, "late")
	if after := cwCommands(t, s); after != before {
		t.Errorf("SetQueuedWait changed a running command:\nbefore %s\nafter %s", before, after)
	}
}

func TestQueuedAgentWaitsNoteIsWrittenOnlyWhenItChanges(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a")
	id, _ := kwQueue(t, s, CommandAgent, "a", cwAt)
	sawSet(t, s, id, "held")
	if _, err := s.DB().Exec(`CREATE TRIGGER saw_no_write BEFORE UPDATE ON commands BEGIN SELECT RAISE(ABORT, 'written'); END`); err != nil {
		t.Fatal(err)
	}
	sawSet(t, s, id, "held")
	if err := s.SetQueuedWait(context.Background(), id, "other"); err == nil {
		t.Error("SetQueuedWait with a new note wrote nothing")
	}
}

func TestQueuedAgentWaitsIgnoresClaimsAndKeeperCommands(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a", "b", "c")
	cwClaim(t, s, "a", "run", 4242)
	claimed, _ := kwQueue(t, s, CommandAgent, "a", cwAt)
	fix, _ := kwQueue(t, s, CommandCIFix, "b", cwAt)
	kwStart(t, s, fix, "owner-1", cwAt)
	besideFix, _ := kwQueue(t, s, CommandAgent, "b", cwAt)
	held, _ := kwQueue(t, s, CommandRetryHeld, "c", cwAt)
	kwStart(t, s, held, "owner-2", cwAt)
	besideHeld, _ := kwQueue(t, s, CommandAgent, "c", cwAt)
	want := map[int64]string{claimed: cwExecutor, besideFix: cwExecutor, besideHeld: cwExecutor}
	if got := sawWaits(t, s, 1); !reflect.DeepEqual(got, want) {
		t.Errorf("waits = %v, want %v", got, want)
	}
}

func TestQueuedAgentWaitsForAnAgentOrGateOfItsTask(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{CommandAgent, CommandGate} {
		s := claimStore(t, nil, "a")
		running, _, err := s.QueueCommand(context.Background(), QueueSpec{Kind: kind, TaskID: "a", Key: "first"}, cwAt)
		if err != nil {
			t.Fatal(err)
		}
		kwStart(t, s, running, "owner-1", cwAt)
		queued, _ := kwQueue(t, s, CommandAgent, "a", cwAt)
		// The running command comes before the note and the full slot class.
		sawSet(t, s, queued, "a note")
		want := map[int64]string{queued: "its task runs another command (" + kind + " " + strconv.FormatInt(running, 10) + ")"}
		if got := sawWaits(t, s, 1); !reflect.DeepEqual(got, want) {
			t.Errorf("running %s: waits = %v, want %v", kind, got, want)
		}
	}
}

func TestQueuedAgentWaitsRefusesAnAgentLimitBelowOne(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil)
	for _, max := range []int{0, -1} {
		_, err := s.QueuedCommandWaits(context.Background(), max, 1)
		if err == nil || !strings.HasSuffix(err.Error(), "max_parallel") {
			t.Errorf("QueuedCommandWaits(%d, 1) = %v; want an error naming max_parallel", max, err)
		}
	}
}
