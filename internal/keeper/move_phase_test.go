package keeper

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// skmGate is a process host with a fake gate: it starts no process, reads the claim of the
// gated task from the store while the gate runs and ends the gate with code. As a runner it
// records the move phase at the start of every agent run and passes the run on.
type skmGate struct {
	runner.Runner
	t      *testing.T
	s      *store.Store
	code   int
	hold   func(ctx context.Context, id string) // runs before the claim is read; nil holds nothing
	mu     sync.Mutex
	seen   map[string][]store.TaskClaim
	agents []string // "<role>: <phase>" of each agent run, on the claim of ids[0]
	ids    []string
}

// skmNewGate makes o gate on a skmGate and claims ids before the pass. The pass leaves such a
// claim to its holder, so it shows afterwards whether a phase was left on it.
func skmNewGate(t *testing.T, o *Options, code int, ids ...string) *skmGate {
	t.Helper()
	ctx := context.Background()
	// The test binary does not run a mill command, so every claim's process counts as alive.
	s, err := store.Open(ctx, o.Paths.DB, store.Options{ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	o.Claimer = store.NewClaimer("keep")
	if err := o.Store.ClaimTasks(ctx, o.Claimer, ids); err != nil {
		t.Fatal(err)
	}
	g := &skmGate{Runner: o.Pipeline.Runner, t: t, s: s, code: code, seen: map[string][]store.TaskClaim{}, ids: ids}
	o.Host, o.Pipeline.Host, o.Pipeline.Runner = g, g, g
	return g
}

// claim reads the claim on task id.
func (g *skmGate) claim(id string) store.TaskClaim {
	g.t.Helper()
	claims, err := g.s.ClaimedTasks(context.Background())
	if err != nil {
		g.t.Error(err)
	}
	c, ok := claims[id]
	if !ok {
		g.t.Errorf("%s is not claimed; claims = %+v", id, claims)
	}
	return c
}

func (g *skmGate) Name() string { return "skm" }

func (g *skmGate) Start(ctx context.Context, spec host.ProcSpec) (host.Handle, error) {
	id, _, _ := strings.Cut(spec.Name, " ")
	if g.hold != nil {
		g.hold(ctx, id)
	}
	c := g.claim(id)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.seen[id] = append(g.seen[id], c)
	return skmRun(g.code), nil
}

func (g *skmGate) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	c := g.claim(g.ids[0])
	g.mu.Lock()
	g.agents = append(g.agents, string(req.Role)+": "+c.MovePhase)
	g.mu.Unlock()
	return g.Runner.Run(ctx, req)
}

// want fails the test unless the gate of task id ran, each time with the claim showing
// "gating after rebase" and its log directory, and no phase is left now.
func (g *skmGate) want(o Options, id string) {
	g.t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.seen[id]) == 0 {
		g.t.Errorf("the gate of %s never ran", id)
	}
	dir := filepath.Join(o.Paths.Runs, id, "keeper")
	for _, c := range g.seen[id] {
		if c.MovePhase != "gating after rebase" || c.MoveLogDir != dir {
			g.t.Errorf("claim of %s during its gate shows %q (logs %q), want gating after rebase (logs %q)", id, c.MovePhase, c.MoveLogDir, dir)
		}
	}
	g.wantNone(id)
}

// wantNone fails the test when a move phase or its log directory is on the claim of id.
func (g *skmGate) wantNone(id string) {
	g.t.Helper()
	if c := g.claim(id); c.MovePhase != "" || c.MoveLogDir != "" {
		g.t.Errorf("claim of %s after the pass shows %q (logs %q), want no phase", id, c.MovePhase, c.MoveLogDir)
	}
}

func (g *skmGate) wantAgents(want ...string) {
	g.t.Helper()
	if !slices.Equal(g.agents, want) {
		g.t.Errorf("agent runs = %q, want %q", g.agents, want)
	}
}

// skmRun is a process that ended with its exit code.
type skmRun int

func (r skmRun) PID() int                 { return 0 }
func (r skmRun) Wait() (host.Exit, error) { return host.Exit{Code: int(r)}, nil }
func (r skmRun) Kill() error              { return nil }

func TestMovePhaseShowsTheGateOfARebasedTaskAndIsClearedAfterThePass(t *testing.T) {
	t.Parallel()
	e := rebasedByRerere(t, "true")
	g := skmNewGate(t, &e.o, 0, taskID)
	e.pass(t)
	g.want(e.o, taskID)
}

func TestMovePhaseIsClearedBeforeTheFixerOfARedGate(t *testing.T) {
	t.Parallel()
	e := rebasedByRerere(t, "true")
	e.fake = runner.NewFake(runner.Script{runner.RoleImplementer: slices.Repeat([]runner.Step{{Error: "agent crashed"}}, 5)})
	e.o.Pipeline.Runner = e.fake
	g := skmNewGate(t, &e.o, 1, taskID)
	e.pass(t)
	if len(g.agents) == 0 {
		t.Errorf("the fixer never ran\n%s", e.out)
	}
	for _, a := range g.agents {
		if a != "implementer: " {
			t.Errorf("agent run = %q, want the implementer without a phase", a)
		}
	}
	g.want(e.o, taskID)
}

func TestMovePhaseShowsTheVerifierAfterAResolution(t *testing.T) {
	t.Parallel()
	for _, verdict := range []string{"pass", "fail"} {
		t.Run("verdict "+verdict, func(t *testing.T) {
			t.Parallel()
			e := setup(t, "true", runner.Script{
				runner.RoleResolver: {resolverStep(map[string]string{"shared.txt": resolved})},
				runner.RoleVerifier: {verdictStep(verdict)},
			})
			e.moveMain(t, "shared.txt", mainSide)
			g := skmNewGate(t, &e.o, 0, taskID)
			e.pass(t)
			g.wantAgents("resolver: resolving conflicts in shared.txt", "verifier: verifying after rebase")
			g.want(e.o, taskID)
		})
	}
}

func TestMovePhaseShowsTheWaitForAGateSlot(t *testing.T) {
	t.Parallel()
	e := rebasedByRerere(t, "true")
	g := skmNewGate(t, &e.o, 0, taskID)
	e.o.MaxParallelGates, e.o.GateSlotPoll = 1, gateSlotPipelinePoll
	release := gateSlotPipelineHold(t, e.o.Store)
	done := e.claimActivityPass()
	e.claimActivityUntil(t, taskID, "the wait for a gate slot", func(c store.TaskClaim) bool {
		return c.MovePhase == "waiting for a free gate slot"
	})
	release()
	if err := <-done; err != nil {
		t.Fatalf("Pass: %v\n%s", err, e.out)
	}
	g.want(e.o, taskID)
}

func TestMovePhaseShowsThePushOfARepublishedTaskAndIsClearedWhenItFails(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ exit, status string }{
		"push succeeds": {"exit 0", store.TaskPublished},
		"push fails":    {"exit 1", store.TaskBlocked},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := publishedRebase(t, "true")
			g := skmNewGate(t, &e.o, 0, taskID)
			l := newClaimActivityLatch(t)
			testenv.WriteExecutable(t, filepath.Join(e.bare, "hooks", "pre-receive"),
				[]byte("#!/bin/sh\ncat >/dev/null\n"+l.script()+"\n"+tc.exit+"\n"))
			done := e.claimActivityPass()
			l.wait(t)
			c := e.claimOf(t, taskID)
			l.open(t)
			if err := <-done; err != nil {
				t.Fatalf("Pass: %v\n%s", err, e.out)
			}
			if c.MovePhase != "re-publishing" {
				t.Errorf("phase during the push = %q, want re-publishing", c.MovePhase)
			}
			if tk, _ := e.o.Store.GetTask(context.Background(), taskID); tk.Status != tc.status {
				t.Errorf("status = %s (%s), want %s", tk.Status, tk.Reason, tc.status)
			}
			g.want(e.o, taskID)
		})
	}
}

func TestMovePhaseShowsTheFanInRestackThenItsGateAndVerifier(t *testing.T) {
	t.Parallel()
	f := remergeConflict(t, runner.Script{
		runner.RoleResolver: {resolverStep(map[string]string{"fan.txt": "one\ntwo\nthree\nfour\nfive a b\n"})},
		runner.RoleVerifier: {verdictStep("pass")},
	})
	g := skmNewGate(t, &f.o, 0, fanInID)
	f.pass(t)
	g.wantAgents("resolver: rebasing onto "+f.bBranch, "verifier: verifying after rebase")
	g.want(f.o, fanInID)
}

func TestMovePhaseIsClearedWhenTheFanInRestackFails(t *testing.T) {
	t.Parallel()
	f := remergeConflict(t, runner.Script{runner.RoleResolver: {{Error: "agent crashed"}}})
	g := skmNewGate(t, &f.o, 0, fanInID)
	f.pass(t)
	g.wantAgents("resolver: rebasing onto " + f.bBranch)
	g.wantNone(fanInID)
}

func TestMovePhaseStaysUntilTheBackgroundGateEnds(t *testing.T) {
	t.Parallel()
	e := pipelinedRestackKeep(t, 1, runner.Script{})
	ids := []string{"g1/t1", "g1/t2"}
	g := skmNewGate(t, &e.o, 0, ids...)
	g.hold = func(ctx context.Context, id string) {
		// t1's gate goes on while the foreground has moved on to its child.
		if id == "g1/t1" && !pipelinedRestackWaitEvent(t, ctx, e.o.Store, "g1/t2", "task-restacked") {
			t.Error("t2 was not restacked while the gate of t1 ran")
		}
	}
	if _, err := Pass(context.Background(), e.o); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		g.want(e.o, id)
	}
}
