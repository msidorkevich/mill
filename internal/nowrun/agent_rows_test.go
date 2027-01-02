package nowrun

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/store"
)

// narQueue queues the agent command of attempt n of role on task at at.
func narQueue(t *testing.T, s *store.Store, task, role string, n int, at time.Time) int64 {
	t.Helper()
	in := agentcmd.Input{Task: task, Attempt: n, Role: role}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	id, queued, err := s.QueueCommand(context.Background(),
		store.QueueSpec{Kind: store.CommandAgent, TaskID: task, Key: agentcmd.Key(in), Input: b}, at)
	if err != nil || !queued {
		t.Fatalf("queue the agent of %s: %v, %v", task, queued, err)
	}
	return id
}

// narStart claims and starts the queued agent command id at at.
func narStart(t *testing.T, s *store.Store, id int64, at time.Time) {
	t.Helper()
	ctx := context.Background()
	c := store.Claimer{Owner: "nar-owner", PID: 7, Command: "run", Executable: "mill"}
	if _, ok, err := s.ClaimCommandPending(ctx, c, at, store.ClaimFilter{Kinds: []string{store.CommandAgent}, IDs: []int64{id}}); err != nil || !ok {
		t.Fatalf("claim agent command %d: %v, %v", id, ok, err)
	}
	if err := s.StartCommand(ctx, id, c.Owner, at); err != nil {
		t.Fatal(err)
	}
}

func TestRowsAgentRunningShowsRoleAttemptAndStart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	addTasks(t, s, "a", "b")
	// An attempt without a command has no row.
	if _, err := s.StartAttempt(ctx, "b", 1, "implementer"); err != nil {
		t.Fatal(err)
	}
	narStart(t, s, narQueue(t, s, "a", "verifier", 2, t0), t0.Add(time.Minute))
	got := rows(t, s, grpOptions(s))
	if len(got) != 1 || got[0].Kind != KindAgent || got[0].What != "verifier" || got[0].State != "#2" ||
		got[0].CommandState != store.CommandRunning || !got[0].Since.Equal(t0.Add(time.Minute)) {
		t.Fatalf("rows = %+v, want one running agent row since the start", got)
	}
	grpWant(t, grouped(t, s, grpOptions(s)), "Running (1)", "a  verifier #2  running 2m04s")
}

func TestRowsAgentRunningWithStepHasStepRow(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	addTasks(t, s, "a")
	id := narQueue(t, s, "a", "implementer", 1, t0)
	narStart(t, s, id, t0)
	if err := s.SetCommandStep(context.Background(), id, "nar-owner", "setup", t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	grpWant(t, grouped(t, s, grpOptions(s)),
		"Running (1)",
		"a  implementer #1  running 3m04s",
		"setup a  running 2m04s  holder nar-owner",
	)
}

func TestRowsAgentQueuedSaysWhyItWaits(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, note string
		maxAgents  int
		want       []string
	}{
		{"full agents", "", 1, []string{"Running (1)", "a  implementer #1  running 3m04s",
			"Queued for a slot (1): agents 1 of 1 in use", "1. b  implementer #3  queued 3m04s"}},
		{"max_in_flight", store.InFlightFullWait(3, 3), 5, []string{"Running (1)", "a  implementer #1  running 3m04s",
			"Queued for a slot (1): max_in_flight 3 of 3 in use", "1. b  implementer #3  queued 3m04s"}},
		{"budget", "the budget of the goal is spent", 5, []string{"Running (1)", "a  implementer #1  running 3m04s",
			"Blocked, clears by itself (1)", "b  implementer #3  queued 3m04s  waits: the budget of the goal is spent"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t)
			addTasks(t, s, "a", "b")
			narStart(t, s, narQueue(t, s, "a", "implementer", 1, t0), t0)
			id := narQueue(t, s, "b", "implementer", 3, t0)
			if err := s.SetQueuedWait(context.Background(), id, tt.note); err != nil {
				t.Fatal(err)
			}
			grpWant(t, grouped(t, s, Options{QueuedWaits: func(ctx context.Context) (map[int64]string, error) {
				return s.QueuedCommandWaits(ctx, tt.maxAgents, maxGates)
			}}), tt.want...)
		})
	}
}

func TestRowsAgentQueuedAreNumberedInStartOrder(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	addTasks(t, s, "a", "b", "c", "d")
	narStart(t, s, narQueue(t, s, "d", "implementer", 1, t0), t0)
	narQueue(t, s, "a", "implementer", 1, t0)
	narQueue(t, s, "b", "verifier", 1, t0.Add(time.Second))
	narQueue(t, s, "c", "verifier", 1, t0.Add(2*time.Second))
	gated(t, s, "b", store.TaskVerified, "")
	gated(t, s, "c", store.TaskPublished, "h-c")
	got := grouped(t, s, Options{QueuedWaits: func(ctx context.Context) (map[int64]string, error) {
		return s.QueuedCommandWaits(ctx, 1, maxGates)
	}})
	var queued []string
	for _, l := range lines(got) {
		if strings.Contains(l, "  queued ") {
			queued = append(queued, l)
		}
	}
	want := []string{"1. b  verifier #1  queued 3m03s", "2. c  verifier #1  queued 3m02s", "3. a  implementer #1  queued 3m04s"}
	if strings.Join(queued, "\n") != strings.Join(want, "\n") {
		t.Fatalf("queued lines = %q, want %q", queued, want)
	}
}

func TestRowsAgentUnreadableInputNamesTheCommand(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	addTasks(t, s, "a")
	queue(t, s, store.CommandAgent, "a") // its input {} names no task or role
	_, err := Rows(context.Background(), s, grpOptions(s))
	if err == nil || !strings.Contains(err.Error(), "agent command 1") {
		t.Fatalf("err = %v, want one naming agent command 1", err)
	}
}
