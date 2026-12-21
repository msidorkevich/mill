package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

const gatePrioPoll = time.Millisecond

// gatePrioSetup is setup with millisecond gate slot polls.
func gatePrioSetup(t *testing.T, checkCmd string, tweak func(*config.Config)) *env {
	t.Helper()
	e := setup(t, checkCmd, runner.Script{}, tweak)
	e.p.GateSlotPoll = gatePrioPoll
	return e
}

// gatePrioHold takes a gate slot as another holder would; release it with the returned func.
func gatePrioHold(t *testing.T, e *env) func() {
	t.Helper()
	release, err := e.p.Store.AcquireGateSlot(context.Background(), store.GateHolder{TaskID: "other", Attempt: 1, PID: os.Getpid()},
		1, gatePrioPoll, func() { t.Error("the test's own slot had to wait: a slot was left held") })
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := release(); err != nil {
			t.Fatal(err)
		}
	}
}

// gatePrioWaitPhase waits until task id is running in phase.
func gatePrioWaitPhase(t *testing.T, e *env, id, phase string) {
	t.Helper()
	testenv.Eventually(t, fmt.Sprintf("%s to run in phase %q", id, phase), func() bool {
		tk, err := e.p.Store.GetTask(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		return tk.Status == store.TaskRunning && tk.Phase == phase
	})
}

type gatePrioResult struct {
	out Outcome
	err error
}

func gatePrioStart(e *env, id string) chan gatePrioResult {
	done := make(chan gatePrioResult, 1)
	go func() {
		out, err := e.p.Run(context.Background(), id)
		done <- gatePrioResult{out, err}
	}()
	return done
}

func gatePrioImpl(file string) []runner.Step {
	return []runner.Step{{Files: map[string]string{file: "x\n"}, Output: json.RawMessage(`{"summary":"s","files_changed":[],"notes":""}`)}}
}

// gatePrioSlotFor is the gate slot request of task id's first attempt.
func gatePrioSlotFor(t *testing.T, e *env, id string) (*gate.Slot, error) {
	t.Helper()
	tk, err := e.p.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return e.p.taskGateSlot(context.Background(), tk, 1, nil)
}

func TestGatePrioSlotRequestCarriesRemainingDependentChain(t *testing.T) {
	t.Parallel()
	e := gatePrioSetup(t, "true", nil)
	// g1/a has no dependents; g1/b is followed by c and then d; g1/c by d.
	e.goal(t, []string{}, []string{}, []string{"b"}, []string{"c"})
	e.task(t, "single")
	for id, want := range map[string]int{"g1/a": 1, "g1/b": 3, "g1/c": 2, "g1/d": 1, "single": 1} {
		s, err := gatePrioSlotFor(t, e, id)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if s.Holder.Priority != want || s.Holder.TaskID != id || s.Holder.Attempt != 1 {
			t.Errorf("%s: holder = %+v, want priority %d", id, s.Holder, want)
		}
	}
}

func TestGatePrioReadErrorFailsTheGateNamingTheTask(t *testing.T) {
	t.Parallel()
	e := gatePrioSetup(t, "true", nil)
	e.goal(t, []string{}, []string{"a"})
	tk, err := e.p.Store.GetTask(context.Background(), "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	head, err := gitx.RevParse(context.Background(), e.root, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.p.Store.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = e.p.taskGate(context.Background(), tk, 1, head, head, gate.Options{Dir: e.root})
	if err == nil {
		t.Fatal("taskGate succeeded although the store could not be read")
	}
	if !strings.Contains(err.Error(), "gate slot priority of task g1/b") {
		t.Fatalf("error = %v, want it to name the task's gate slot priority", err)
	}
}

func TestGatePrioOnChainGateRunsBeforeEarlierQueuedOffChainGate(t *testing.T) {
	t.Parallel()
	record := filepath.Join(t.TempDir(), "gates")
	// Each gate appends the task it checks: b's worktree has b.txt.
	check := "if [ -e b.txt ]; then echo b >> '" + record + "'; else echo a >> '" + record + "'; fi"
	e := gatePrioSetup(t, check, func(c *config.Config) { c.MaxParallel = 2; c.MaxParallelGates = 1 })
	pass := []runner.Step{verdict("pass")}
	e.fake = runner.NewFake(runner.FakeScript{Tasks: map[string]runner.Script{
		"g1/a": {runner.RoleImplementer: gatePrioImpl("a.txt"), runner.RoleVerifier: pass},
		"g1/b": {runner.RoleImplementer: gatePrioImpl("b.txt"), runner.RoleVerifier: pass},
	}})
	e.p.Runner = e.fake
	// g1/c depends on g1/b, so b is on a chain of two; a has no dependents.
	e.goal(t, []string{}, []string{}, []string{"b"})

	release := gatePrioHold(t, e)
	offChain := gatePrioStart(e, "g1/a")
	gatePrioWaitPhase(t, e, "g1/a", store.PhaseGateWait)
	onChain := gatePrioStart(e, "g1/b")
	gatePrioWaitPhase(t, e, "g1/b", store.PhaseGateWait)
	release()

	for id, done := range map[string]chan gatePrioResult{"g1/a": offChain, "g1/b": onChain} {
		r := testenv.Receive(t, "the end of the run of "+id, done)
		if r.err != nil || r.out.Status != store.TaskVerified {
			t.Fatalf("%s: %+v, %v\n%s", id, r.out, r.err, e.out)
		}
	}
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(strings.Fields(string(data)), " "); got != "b a" {
		t.Fatalf("gate order = %q, want the on-chain task b before the earlier-queued a", got)
	}
}
