package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

const gateSlotPipelinePoll = time.Millisecond

// gateSlotPipelineSetup is setup with millisecond gate slot polls.
func gateSlotPipelineSetup(t *testing.T, checkCmd string, script runner.Script, tweak func(*config.Config)) *env {
	t.Helper()
	e := setup(t, checkCmd, script, tweak)
	e.p.GateSlotPoll = gateSlotPipelinePoll
	return e
}

// gateSlotPipelineHold takes a gate slot as another holder would; release it with the
// returned func.
func gateSlotPipelineHold(t *testing.T, e *env) func() {
	t.Helper()
	release, err := e.p.Store.AcquireGateSlot(context.Background(), store.GateHolder{TaskID: "other", Attempt: 1, PID: os.Getpid()},
		1, gateSlotPipelinePoll, func() { t.Error("the test's own slot had to wait: a slot was left held") })
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := release(); err != nil {
			t.Fatal(err)
		}
	}
}

// gateSlotPipelineCheckFree fails the test when the task runs left a gate slot held. A gate
// command ends in the store, which ends the task's wait, before the executor releases its
// slot, so it first stops the executor, which returns only after its releases.
func gateSlotPipelineCheckFree(t *testing.T, e *env) {
	t.Helper()
	e.stopGates()
	gateSlotPipelineHold(t, e)()
}

// gateSlotPipelineWaitPhase waits until task id is running in phase.
func gateSlotPipelineWaitPhase(t *testing.T, e *env, id, phase string) {
	t.Helper()
	gateSlotPipelineWaitAnyPhase(t, e, []string{id}, phase)
}

// gateSlotPipelineWaitAnyPhase waits until one of ids is running in phase.
func gateSlotPipelineWaitAnyPhase(t *testing.T, e *env, ids []string, phase string) {
	t.Helper()
	testenv.Eventually(t, fmt.Sprintf("one of %v to run in phase %q", ids, phase), func() bool {
		for _, id := range ids {
			tk, err := e.p.Store.GetTask(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			if tk.Status == store.TaskRunning && tk.Phase == phase {
				return true
			}
		}
		return false
	})
}

// gateSlotPipelineWaitCommand waits until the queued and running commands satisfy ok.
func gateSlotPipelineWaitCommand(t *testing.T, e *env, ok func([]store.Command) bool) {
	t.Helper()
	testenv.Eventually(t, "the gate commands to reach the expected state", func() bool {
		cs, err := e.p.Store.CommandQueue(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return ok(cs)
	})
}

type gateSlotPipelineResult struct {
	out Outcome
	err error
}

func gateSlotPipelineStart(e *env, ctx context.Context, id string) chan gateSlotPipelineResult {
	done := make(chan gateSlotPipelineResult, 1)
	go func() {
		out, err := e.p.Run(ctx, id)
		done <- gateSlotPipelineResult{out, err}
	}()
	return done
}

func gateSlotPipelineWait(t *testing.T, done chan gateSlotPipelineResult) gateSlotPipelineResult {
	t.Helper()
	return testenv.Receive(t, "the end of the task run", done)
}

// gateSlotPipelineRendezvous holds each implementer run until n of them are running at once,
// which proves the agents run concurrently; it fails the run when they have not met when hang
// (testenv.HangContext) ends.
type gateSlotPipelineRendezvous struct {
	inner   runner.Runner
	hang    context.Context
	n       int
	mu      sync.Mutex
	arrived int
	all     chan struct{}
}

func (r *gateSlotPipelineRendezvous) Name() string { return "rendezvous" }
func (r *gateSlotPipelineRendezvous) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	if req.Role == runner.RoleImplementer {
		r.mu.Lock()
		r.arrived++
		if r.arrived == r.n {
			close(r.all)
		}
		r.mu.Unlock()
		select {
		case <-r.all:
		case <-r.hang.Done():
			return runner.Result{}, errors.New("implementers did not run concurrently")
		}
	}
	return r.inner.Run(ctx, req)
}

func TestGateSlotGatesOfConcurrentTasksNeverOverlapWhileAgentsDo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	record := filepath.Join(dir, "gates")
	open := filepath.Join(dir, "open")
	// Each gate records its start and end; overlapping gates would interleave the lines. A gate
	// holds its slot until the test sees the other task waiting for one.
	check := "echo start >> '" + record + "'; while [ ! -e '" + open + "' ]; do sleep 0.01; done; echo end >> '" + record + "'"
	step := func(file string) []runner.Step {
		return []runner.Step{{Files: map[string]string{file: "x\n"}, Output: json.RawMessage(`{"summary":"s","files_changed":[],"notes":""}`)}}
	}
	pass := []runner.Step{verdict("pass")}
	// The default config: max_parallel_gates = 1.
	e := gateSlotPipelineSetup(t, check, runner.Script{}, func(c *config.Config) { c.MaxParallel = 2 })
	if e.p.Cfg.MaxParallelGates != 1 {
		t.Fatalf("default max_parallel_gates = %d, want 1", e.p.Cfg.MaxParallelGates)
	}
	e.fake = runner.NewFake(runner.FakeScript{Tasks: map[string]runner.Script{
		"g1/a": {runner.RoleImplementer: step("a.txt"), runner.RoleVerifier: pass},
		"g1/b": {runner.RoleImplementer: step("b.txt"), runner.RoleVerifier: pass},
	}})
	e.p.Runner = &gateSlotPipelineRendezvous{inner: e.fake, hang: testenv.HangContext(t), n: 2, all: make(chan struct{})}
	e.goal(t, []string{}, []string{})

	ids := []string{"g1/a", "g1/b"}
	var runs []chan gateSlotPipelineResult
	for _, id := range ids {
		runs = append(runs, gateSlotPipelineStart(e, context.Background(), id))
	}
	gateSlotPipelineWaitAnyPhase(t, e, ids, store.PhaseGateWait)
	if err := os.WriteFile(open, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for i, done := range runs {
		r := gateSlotPipelineWait(t, done)
		if r.err != nil || r.out.Status != store.TaskVerified {
			t.Fatalf("%s: %+v, %v\n%s", ids[i], r.out, r.err, e.out)
		}
	}
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(data)); strings.Join(got, " ") != "start end start end" {
		t.Fatalf("gate start/end = %v, want two gates one after the other", got)
	}
	for _, id := range ids {
		if !strings.Contains(e.out.String(), id+" a1 gate      queued as gate command") {
			t.Errorf("the gate of %s was not queued as a gate command:\n%s", id, e.out)
		}
	}
	gateSlotPipelineCheckFree(t, e)
}

func TestGateSlotWaitingTaskIsInWaitPhaseThenGate(t *testing.T) {
	t.Parallel()
	e := gateSlotPipelineSetup(t, "test -f hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, nil)
	e.task(t, "waits")
	release := gateSlotPipelineHold(t, e)
	done := gateSlotPipelineStart(e, context.Background(), "waits")
	gateSlotPipelineWaitPhase(t, e, "waits", store.PhaseGateWait)
	if evs := e.events(t, "waits", "task-gate"); len(evs) != 0 {
		t.Fatalf("the gate ran while every slot was held: %v", evs)
	}
	release()
	r := gateSlotPipelineWait(t, done)
	if r.err != nil || r.out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v, %v\n%s", r.out, r.err, e.out)
	}
	if evs := e.events(t, "waits", "task-gate"); len(evs) != 1 {
		t.Fatalf("task-gate events = %v", evs)
	}
	gateSlotPipelineCheckFree(t, e)
}

func TestGateSlotIsReleasedAfterFailingGate(t *testing.T) {
	t.Parallel()
	e := gateSlotPipelineSetup(t, "false", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
	}, func(c *config.Config) { c.MaxAttempts = 1; c.GateRerun = true })
	e.task(t, "red")
	out := e.run(t, "red")
	if out.Status != store.TaskBlocked {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	gateSlotPipelineCheckFree(t, e)
}

func TestGateSlotIsReleasedWhenCancelledDuringGate(t *testing.T) {
	t.Parallel()
	never := filepath.Join(t.TempDir(), "never")
	e := gateSlotPipelineSetup(t, "while [ ! -e '"+never+"' ]; do sleep 0.01; done", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
	}, nil)
	e.task(t, "cut")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := gateSlotPipelineStart(e, ctx, "cut")
	gateSlotPipelineWaitPhase(t, e, "cut", store.PhaseGateWait)
	gateSlotPipelineWaitCommand(t, e, func(cs []store.Command) bool {
		return len(cs) == 1 && cs[0].TaskID == "cut" && cs[0].State == store.CommandRunning
	})
	cancel()
	r := gateSlotPipelineWait(t, done)
	if r.err != nil || r.out.Status != store.TaskBlocked || r.out.Reason != "interrupted" {
		t.Fatalf("outcome = %+v, %v\n%s", r.out, r.err, e.out)
	}
	// The gate command goes on without the task; once it ends its slot is released.
	if err := os.WriteFile(never, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	gateSlotPipelineWaitCommand(t, e, func(cs []store.Command) bool { return len(cs) == 0 })
	gateSlotPipelineCheckFree(t, e)
}

func TestGateSlotWaitEndsWhenCancelled(t *testing.T) {
	t.Parallel()
	e := gateSlotPipelineSetup(t, "true", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
	}, nil)
	e.task(t, "queued")
	release := gateSlotPipelineHold(t, e)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := gateSlotPipelineStart(e, ctx, "queued")
	gateSlotPipelineWaitPhase(t, e, "queued", store.PhaseGateWait)
	cancel()
	r := gateSlotPipelineWait(t, done)
	if r.err != nil || r.out.Status != store.TaskBlocked || r.out.Reason != "interrupted" {
		t.Fatalf("outcome = %+v, %v\n%s", r.out, r.err, e.out)
	}
	if evs := e.events(t, "queued", "task-gate"); len(evs) != 0 {
		t.Fatalf("the gate ran although the wait was cancelled: %v", evs)
	}
	release()
	gateSlotPipelineCheckFree(t, e)
}

func TestTaskGateWithoutGateEndFailsAndQueuesNothing(t *testing.T) {
	t.Parallel()
	e := gateSlotPipelineSetup(t, "true", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
	}, nil)
	e.task(t, "orphan")
	// Every slot is held, so a command the pipeline queued would still be in the queue.
	release := gateSlotPipelineHold(t, e)
	defer release()
	e.p.GateEnd = nil
	_, err := e.p.Run(context.Background(), "orphan")
	if err == nil || !strings.Contains(err.Error(), "no GateEnd") {
		t.Fatalf("Run error = %v, want one saying the pipeline has no GateEnd\n%s", err, e.out)
	}
	cs, err := e.p.Store.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 0 {
		t.Fatalf("queued commands = %+v, want none: no executor waits for them", cs)
	}
	// The implementer's agent command is the only one there ever was.
	if c, err := e.p.Store.CommandByID(context.Background(), 1); err != nil || c.Kind != store.CommandAgent {
		t.Fatalf("command 1 = %+v, %v; want the implementer's", c, err)
	}
	if _, err := e.p.Store.CommandByID(context.Background(), 2); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("command 2: err = %v, want not found: no gate was queued", err)
	}
	if evs := e.events(t, "orphan", "task-gate"); len(evs) != 0 {
		t.Fatalf("task-gate events = %v, want none", evs)
	}
}

func TestTaskGateWaitEndsWhenGateEndCloses(t *testing.T) {
	t.Parallel()
	e := gateSlotPipelineSetup(t, "true", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
	}, nil)
	e.task(t, "stranded")
	// Every slot is held, so the queued command stays queued while the executor the task
	// waits on ends.
	release := gateSlotPipelineHold(t, e)
	end := make(chan struct{})
	e.p.GateEnd = end
	done := gateSlotPipelineStart(e, context.Background(), "stranded")
	gateSlotPipelineWaitPhase(t, e, "stranded", store.PhaseGateWait)
	gateSlotPipelineWaitCommand(t, e, func(cs []store.Command) bool {
		return len(cs) == 1 && cs[0].TaskID == "stranded" && cs[0].State == store.CommandQueued
	})
	close(end)
	r := gateSlotPipelineWait(t, done)
	if r.err == nil || !strings.Contains(r.err.Error(), "ended while it is queued") {
		t.Fatalf("outcome = %+v, %v, want an error saying what runs the gate command ended\n%s", r.out, r.err, e.out)
	}
	if evs := e.events(t, "stranded", "task-gate"); len(evs) != 0 {
		t.Fatalf("task-gate events = %v, want none: the gate never ran", evs)
	}
	release()
	gateSlotPipelineWaitCommand(t, e, func(cs []store.Command) bool { return len(cs) == 0 })
}

func TestGateSlotHoldersShareTheSlots(t *testing.T) {
	t.Parallel()
	e := gateSlotPipelineSetup(t, "true", nil, func(c *config.Config) { c.MaxParallelGates = 1 })
	ctx := context.Background()
	keeper := e.p.GateSlot(store.GateHolder{TaskID: "keeper", Attempt: 1}, nil)
	release, err := keeper.Store.AcquireGateSlot(ctx, keeper.Holder, keeper.Max, keeper.Poll, keeper.OnWait)
	if err != nil {
		t.Fatal(err)
	}
	waited := make(chan struct{})
	s := e.p.GateSlot(store.GateHolder{TaskID: "merge", Attempt: 2}, func() { close(waited) })
	if s.Store != e.p.Store || s.Max != 1 || s.Poll != gateSlotPipelinePoll || s.Holder.PID != os.Getpid() {
		t.Fatalf("slot = %+v", s)
	}
	type acquired struct {
		release func() error
		err     error
	}
	got := make(chan acquired, 1)
	go func() {
		r, err := s.Store.AcquireGateSlot(ctx, s.Holder, s.Max, s.Poll, s.OnWait)
		got <- acquired{r, err}
	}()
	testenv.Receive(t, "the merge holder to wait for the kept slot", waited)
	if err := release(); err != nil {
		t.Fatal(err)
	}
	a := testenv.Receive(t, "the merge holder's slot after the release", got)
	if a.err != nil {
		t.Fatalf("GateSlot holder after release: %v", a.err)
	}
	if err := a.release(); err != nil {
		t.Fatal(err)
	}
}
