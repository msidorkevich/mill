package syncer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// skmGate is a process host with a fake gate: it starts no process, reads the claim of the
// gated task from the store while the gate runs and ends the gate with code.
type skmGate struct {
	t    *testing.T
	s    *store.Store
	code int
	hold func(ctx context.Context, id string) // runs before the claim is read; nil holds nothing
	mu   sync.Mutex
	seen map[string][]store.TaskClaim
}

// skmNewGate makes o gate on a skmGate and claims ids before the sync. The sync leaves such a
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
	o.Claimer = store.NewClaimer("sync")
	if err := o.Store.ClaimTasks(ctx, o.Claimer, ids); err != nil {
		t.Fatal(err)
	}
	g := &skmGate{t: t, s: s, code: code, seen: map[string][]store.TaskClaim{}}
	o.Host = g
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

// want fails the test unless the gate of task id ran, each time with the claim showing
// "gating after rebase" and the log directory of gate phase, and no phase is left now.
func (g *skmGate) want(o Options, id, phase string) {
	g.t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.seen[id]) == 0 {
		g.t.Errorf("the gate of %s never ran", id)
	}
	dir := filepath.Join(o.Paths.Runs, id, phase)
	for _, c := range g.seen[id] {
		if c.MovePhase != "gating after rebase" || c.MoveLogDir != dir {
			g.t.Errorf("claim of %s during its gate shows %q (logs %q), want gating after rebase (logs %q)", id, c.MovePhase, c.MoveLogDir, dir)
		}
	}
	if c := g.claim(id); c.MovePhase != "" || c.MoveLogDir != "" {
		g.t.Errorf("claim of %s after the sync shows %q (logs %q), want no phase", id, c.MovePhase, c.MoveLogDir)
	}
}

// skmRun is a process that ended with its exit code.
type skmRun int

func (r skmRun) PID() int                 { return 0 }
func (r skmRun) Wait() (host.Exit, error) { return host.Exit{Code: int(r)}, nil }
func (r skmRun) Kill() error              { return nil }

// skmDuring runs a sync and returns the claim on id read while the latch l holds it.
func skmDuring(t *testing.T, o Options, l claimActivityLatch, id string) store.TaskClaim {
	t.Helper()
	done := claimActivitySync(o)
	l.wait(t, done)
	c := claimOf(t, o, id)
	l.open(t)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	return c
}

func skmStatus(t *testing.T, o Options, id, want string) {
	t.Helper()
	tk, err := o.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != want {
		t.Errorf("%s = %s (%s), want %s", id, tk.Status, tk.Reason, want)
	}
}

func TestMovePhaseShowsTheGateOfARestackedTaskAndIsClearedAfterTheSync(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		code   int
		status string
	}{
		"gate passes": {0, store.TaskVerified},
		"gate fails":  {1, store.TaskBlocked},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := stackedGoal(t, false)
			g := skmNewGate(t, &o, tc.code, "g1/b")
			if _, err := Sync(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			g.want(o, "g1/b", "sync")
			skmStatus(t, o, "g1/b", tc.status)
		})
	}
}

func TestMovePhaseShowsTheGateOfATaskMovedByAnEarlierSync(t *testing.T) {
	t.Parallel()
	o := stackedGoal(t, false)
	ctx := context.Background()
	first := o
	first.Cfg.CheckCmd = "true"
	if _, err := Sync(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := o.Store.BlockRestack(ctx, "g1/b", store.TaskVerified, "sync: not gated"); err != nil {
		t.Fatal(err)
	}
	g := skmNewGate(t, &o, 0, "g1/b")
	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Restacked) != 0 || len(res.Restored) != 1 {
		t.Fatalf("result = %+v, want b restored without a restack", res)
	}
	g.want(o, "g1/b", "sync")
}

func TestMovePhaseShowsTheWaitForAGateSlot(t *testing.T) {
	t.Parallel()
	o := stackedGoal(t, false)
	g := skmNewGate(t, &o, 0, "g1/b")
	o.MaxParallelGates, o.GateSlotPoll = 1, time.Millisecond
	release, err := o.Store.AcquireGateSlot(context.Background(), store.GateHolder{TaskID: "other", Attempt: 1, PID: o.Claimer.PID},
		1, time.Millisecond, func() { t.Error("the test's own slot had to wait: a slot was left held") })
	if err != nil {
		t.Fatal(err)
	}
	done := claimActivitySync(o)
	claimUntil(t, o, "g1/b", "the wait for a gate slot", func(c store.TaskClaim) bool {
		return c.MovePhase == "waiting for a free gate slot"
	})
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	g.want(o, "g1/b", "sync")
}

func TestMovePhaseShowsThePushOfARepublishedTask(t *testing.T) {
	t.Parallel()
	o, bare := publishedStack(t)
	g := skmNewGate(t, &o, 0, "g1/b")
	o.Cfg.CheckCmd = "a check that has not passed yet"
	if c := skmDuring(t, o, pushLatch(t, bare), "g1/b"); c.MovePhase != "re-publishing" {
		t.Errorf("phase during the push = %q, want re-publishing", c.MovePhase)
	}
	g.want(o, "g1/b", "sync")
}

// A published head that no gate passed at is gated by the publish itself, before its push.
func TestMovePhaseShowsTheGateThenThePushWhenTheRepublishGates(t *testing.T) {
	t.Parallel()
	o, bare := publishedStack(t)
	ctx := context.Background()
	if _, err := Sync(ctx, o); err != nil {
		t.Fatal(err)
	}
	br, err := o.Store.GetBranch(ctx, "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	br.HeadSHA = writeCommit(t, br.Worktree, "b2.txt", "more work on b")
	if err := o.Store.SetBranchHead(ctx, br); err != nil {
		t.Fatal(err)
	}
	g := skmNewGate(t, &o, 0, "g1/b")
	c := skmDuring(t, o, pushLatch(t, bare), "g1/b")
	if c.MovePhase != "re-publishing" || c.MoveLogDir != "" {
		t.Errorf("claim during the push shows %q (logs %q), want re-publishing", c.MovePhase, c.MoveLogDir)
	}
	g.want(o, "g1/b", "publish")
}

func TestMovePhaseIsClearedWhenTheRepublishFails(t *testing.T) {
	t.Parallel()
	o, bare := publishedStack(t)
	g := skmNewGate(t, &o, 0, "g1/b")
	o.Cfg.CheckCmd = "a check that has not passed yet"
	testenv.WriteExecutable(t, filepath.Join(strings.TrimSpace(bare), "hooks", "pre-receive"), []byte("#!/bin/sh\nexit 1\n"))
	if _, err := Sync(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	skmStatus(t, o, "g1/b", store.TaskBlocked)
	g.want(o, "g1/b", "sync")
}

func TestMovePhaseStaysUntilTheBackgroundGateEnds(t *testing.T) {
	t.Parallel()
	o, _, _ := pipelinedRestackStack(t, 1)
	ids := []string{"g1/t1", "g1/t2", "g1/t3"}
	g := skmNewGate(t, &o, 0, ids...)
	g.hold = func(ctx context.Context, id string) {
		// t1's gate goes on while the foreground has moved on to its children.
		if id == "g1/t1" && !pipelinedRestackWaitEvent(t, ctx, o.Store, "g1/t3", "task-restacked") {
			t.Error("t3 was not restacked while the gate of t1 ran")
		}
	}
	if _, err := Sync(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		g.want(o, id, "sync")
	}
}

func TestMovePhaseShowsTheFanInRestackThenItsGate(t *testing.T) {
	t.Parallel()
	o, _ := fixture(t)
	goal, _ := keepGoingFanInGoal(t, o)
	id := store.TaskID(goal, "c")
	g := skmNewGate(t, &o, 0, id)
	// The restack checks the moved parent out: a smudge filter holds it there (mill's git runs
	// no hooks).
	l := newClaimActivityLatch(t)
	filter := filepath.Join(t.TempDir(), "smudge")
	testenv.WriteExecutable(t, filter, []byte("#!/bin/sh\n("+l.script()+") </dev/null >/dev/null\ncat\n"))
	git(t, o.Paths.Root, "config", "filter.skm.smudge", testenv.Quote(filter))
	if err := os.WriteFile(filepath.Join(o.Paths.Root, ".git", "info", "attributes"), []byte("*.txt filter=skm\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := skmDuring(t, o, l, id)
	if want := "rebasing onto mill/" + goal + "/b"; c.MovePhase != want {
		t.Errorf("phase during the fan-in restack = %q, want %q", c.MovePhase, want)
	}
	g.want(o, id, "sync")
}
