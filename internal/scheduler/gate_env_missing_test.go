package scheduler

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
)

// gateEnvBlock records task id's gate environment block: the event the pipeline appends,
// then the block in phase gate.
func gateEnvBlock(t *testing.T, s *store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.AppendEvent(ctx, pipeline.EventGateEnvMissing, "", id, map[string]any{
		"attempt": 1, "command": "make check", "program": "gotool", "path_head": []string{"/usr/bin", "/bin"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, id, store.TaskBlocked, store.PhaseGate, "the gate environment cannot run `make check`"); err != nil {
		t.Fatal(err)
	}
}

// TestGateEnvMissingBlockedTasksBothRunWithoutBaseCheck covers the two tasks of a gate
// environment block: one was blocked on its starting point before, the other was not. Both
// are retried the same way: started (their run re-runs the gate at the head), never sent
// through the base check.
func TestGateEnvMissingBlockedTasksBothRunWithoutBaseCheck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	baseCheckBlockOnBase(t, s, a)
	gateEnvBlock(t, s, a)
	if err := s.SetTaskStatus(ctx, b, store.TaskRunning, store.PhaseGate, ""); err != nil {
		t.Fatal(err)
	}
	gateEnvBlock(t, s, b)
	f := newFake(s)
	check := &baseCheckRecorder{reason: "the base still fails"}

	res, out := baseCheckRun(t, s, g, f, check.check)

	if res.Status != store.GoalDone {
		t.Errorf("goal = %+v, want done\n%s", res, out)
	}
	if got := check.called(); len(got) != 0 {
		t.Errorf("BaseCheck calls = %v, want none", got)
	}
	for _, id := range []string{a, b} {
		if f.index("start "+id) < 0 {
			t.Errorf("RunTask was not called for %s: %v", id, f.events)
		}
		if tk := status(t, s, id); tk.Status != store.TaskVerified {
			t.Errorf("%s = %s, want verified", id, tk.Status)
		}
	}
}
