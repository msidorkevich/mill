package scheduler

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// fgfSpec is a task spec with no owned files, so no task waits for another's files.
func fgfSpec(id string, deps ...string) taskspec.Spec {
	if deps == nil {
		deps = []string{}
	}
	return taskspec.Spec{ID: id, Title: id, Kind: "implement", Spec: "do " + id, Acceptance: []string{"works"},
		Checks: []string{}, Owns: []string{}, Size: "S", DependsOn: deps}
}

// fgfApprove creates and approves a goal of the given tasks and returns its id.
func fgfApprove(t *testing.T, s *store.Store, title string, tasks ...taskspec.Spec) string {
	t.Helper()
	ctx := context.Background()
	g, err := s.CreateGoal(ctx, title, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, plan.Plan{Goal: title, Assumptions: []string{}, Tasks: tasks}); err != nil {
		t.Fatal(err)
	}
	return g.ID
}

// fgfMode says which gate-flaky-blocked events fgfRun records before the run.
type fgfMode int

const (
	fgfNone           fgfMode = iota // no task is held
	fgfHeld                          // a blocked task is held for fix goal B
	fgfNotBlocked                    // pending tasks carry events, one naming B, one corrupt
	fgfCorruptBlocked                // a blocked task carries a corrupt event
)

// fgfHold makes a one-task goal named title, sets its task to status and appends a
// gate-flaky-blocked event with data d to it. It returns the task's id.
func fgfHold(t *testing.T, s *store.Store, title, status string, d any) string {
	t.Helper()
	ctx := context.Background()
	g := fgfApprove(t, s, title, fgfSpec("h"))
	id := store.TaskID(g, "h")
	if status == store.TaskBlocked {
		if err := s.SetTaskStatus(ctx, id, store.TaskBlocked, store.PhaseGate, "held for a flaky test"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AppendEvent(ctx, "gate-flaky-blocked", "", id, d); err != nil {
		t.Fatal(err)
	}
	return id
}

// fgfRun runs every goal with one agent slot. Goal A is a chain of three tasks and B is a
// one-task fix goal; mode says which holds are recorded first. It returns the ids of the
// tasks in start order, the goal ids, the id of the held task (if any) and the run's error.
func fgfRun(t *testing.T, mode fgfMode) (starts []string, a, b, held string, runErr error) {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	a = fgfApprove(t, s, "A", fgfSpec("a1"), fgfSpec("a2", "a1"), fgfSpec("a3", "a2"))
	pl := plan.Plan{Goal: "fix", Assumptions: []string{}, Tasks: []taskspec.Spec{fgfSpec("fix")}}
	_, b, err = s.ProposeFlakyFix(ctx, store.TaskID(a, "a1"), []store.FlakyName{{Kind: store.FlakyTest, Name: "TestFlaky"}},
		func([]store.FlakyName) (string, json.RawMessage, error) {
			raw, err := json.Marshal(pl)
			return pl.Goal, raw, err
		})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, b, pl); err != nil {
		t.Fatal(err)
	}
	valid := store.GateFlakyBlockedData{Commands: []string{"make check"}, Tests: map[string][]string{"make check": {"TestFlaky"}}, Goals: []string{b}}
	corrupt := map[string]any{"goals": "not-a-list"}
	switch mode {
	case fgfHeld:
		held = fgfHold(t, s, "H", store.TaskBlocked, valid)
	case fgfNotBlocked:
		fgfHold(t, s, "H", store.TaskPending, valid)
		fgfHold(t, s, "C", store.TaskPending, corrupt)
	case fgfCorruptBlocked:
		held = fgfHold(t, s, "H", store.TaskBlocked, corrupt)
	}
	f := newFake(s)
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Sleep: pollSleep}
	_, runErr = sch.Run(ctx, RunOptions{})
	// Run has returned, so every start has been sent.
	for {
		select {
		case id := <-f.started:
			starts = append(starts, id)
			continue
		default:
		}
		break
	}
	return starts, a, b, held, runErr
}

func TestFlakyFixGoalStartsBeforeLongerChainsWhenTasksAreHeld(t *testing.T) {
	t.Parallel()
	starts, _, b, _, err := fgfRun(t, fgfHeld)
	if err != nil {
		t.Fatal(err)
	}
	if want := store.TaskID(b, "fix"); len(starts) == 0 || starts[0] != want {
		t.Errorf("starts = %v, want the fix goal's task %s first", starts, want)
	}
}

func TestFlakyFixGoalKeepsChainOrderWithoutHeldTasks(t *testing.T) {
	t.Parallel()
	starts, a, _, _, err := fgfRun(t, fgfNone)
	if err != nil {
		t.Fatal(err)
	}
	if want := store.TaskID(a, "a1"); len(starts) == 0 || starts[0] != want {
		t.Errorf("starts = %v, want the head of the longer chain %s first", starts, want)
	}
}

func TestFlakyFixGoalIgnoresHoldEventsOfTasksThatAreNotBlocked(t *testing.T) {
	t.Parallel()
	starts, a, _, _, err := fgfRun(t, fgfNotBlocked)
	if err != nil {
		t.Fatalf("run failed on a hold event of a task that is not blocked: %v", err)
	}
	if want := store.TaskID(a, "a1"); len(starts) == 0 || starts[0] != want {
		t.Errorf("starts = %v, want the head of the longer chain %s first", starts, want)
	}
}

func TestFlakyFixGoalStopsThePollWhenAHoldCannotBeRead(t *testing.T) {
	t.Parallel()
	starts, _, _, held, err := fgfRun(t, fgfCorruptBlocked)
	if err == nil {
		t.Fatalf("run succeeded, want an error naming %s; starts = %v", held, starts)
	}
	if !strings.Contains(err.Error(), held) {
		t.Errorf("error = %q, want it to name the task %s", err, held)
	}
	if len(starts) != 0 {
		t.Errorf("starts = %v, want no task started", starts)
	}
}
