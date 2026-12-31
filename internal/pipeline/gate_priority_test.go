package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

const gatePrioPoll = time.Millisecond

type gatePrioResult struct {
	out Outcome
	err error
}

func gatePrioImpl(file string) []runner.Step {
	return []runner.Step{{Files: map[string]string{file: "x\n"}, Output: json.RawMessage(`{"summary":"s","files_changed":[],"notes":""}`)}}
}

// gatePrioQueued returns the queued or running gate command of task id, if any.
func gatePrioQueued(t *testing.T, e *env, id string) (store.Command, bool) {
	t.Helper()
	ws, err := e.p.Store.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range ws {
		if w.Kind == store.CommandGate && w.TaskID == id {
			return w, true
		}
	}
	return store.Command{}, false
}

func TestGateOfAnAttemptIsAQueuedGateCommandTheAttemptWaitsFor(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	check := fmt.Sprintf("touch '%s'; while [ ! -e '%s' ]; do sleep 0.01; done", started, release)
	e := setup(t, check, runner.Script{
		runner.RoleImplementer: gatePrioImpl("hello.txt"),
		runner.RoleVerifier:    []runner.Step{verdict("pass")},
	}, nil)
	e.p.GateAwaitPoll = gatePrioPoll
	e.task(t, "t1")
	done := make(chan gatePrioResult, 1)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		out, err := e.p.Run(context.Background(), "t1")
		done <- gatePrioResult{out, err}
	}()
	var cmd store.Command
	testenv.EventuallyUntil(t, "the gate of t1 to run as a gate command", func() bool {
		if _, err := os.Stat(started); err != nil {
			return false
		}
		var ok bool
		cmd, ok = gatePrioQueued(t, e, "t1")
		return ok
	}, testenv.End{What: "the run of t1 returned", C: ended})
	if cmd.Priority != 0 {
		t.Errorf("gate command priority = %d, want 0 for a task never verified", cmd.Priority)
	}
	tk, err := e.p.Store.GetTask(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskRunning || tk.Phase != store.PhaseGateWait {
		t.Errorf("task while its gate command runs: %s / %q, want running / %q", tk.Status, tk.Phase, store.PhaseGateWait)
	}
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r := testenv.Receive(t, "the run of t1", done)
	if r.err != nil || r.out.Status != "verified" {
		t.Fatalf("run = %+v, %v; want verified", r.out, r.err)
	}
	last, ok, err := e.p.Store.LatestEndedCommand(context.Background(), store.CommandGate, "t1")
	if err != nil || !ok {
		t.Fatalf("ended gate command of t1: %v, %v", ok, err)
	}
	if last.ID != cmd.ID || last.State != store.CommandDone {
		t.Errorf("ended gate command = %d %s, want %d %s", last.ID, last.State, cmd.ID, store.CommandDone)
	}
}

func TestGateOfAVerifiedOrPublishedTaskIsQueuedWithPriorityOne(t *testing.T) {
	t.Parallel()
	for _, status := range []string{store.TaskVerified, store.TaskPublished} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			e := setup(t, "true", runner.Script{}, nil)
			e.p.GateAwaitPoll = gatePrioPoll
			e.task(t, "t1")
			tk, err := e.p.Store.GetTask(context.Background(), "t1")
			if err != nil {
				t.Fatal(err)
			}
			tk.Status = status
			head, err := gitx.RevParse(context.Background(), e.root, "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			// The task has no branch, so the gate command cannot run; only its row matters.
			if _, err := e.p.taskGate(context.Background(), tk, 1, head, head, gate.Options{Dir: e.root, Cmds: []string{"true"}}); err == nil {
				t.Fatal("the gate of a task without a branch succeeded")
			}
			w, ok, err := e.p.Store.LatestEndedCommand(context.Background(), store.CommandGate, "t1")
			if err != nil || !ok {
				t.Fatalf("ended gate command of t1: %v, %v", ok, err)
			}
			if w.Priority != 1 {
				t.Errorf("gate command priority = %d, want 1", w.Priority)
			}
		})
	}
}
