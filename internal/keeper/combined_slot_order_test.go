package keeper

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

// slotOrderSecondGoal adds a second goal to e with one task, l, whose verified branch adds
// <l>.txt from the remote base and was gated at its head.
func slotOrderSecondGoal(t *testing.T, e *combinedEnv, l string) {
	t.Helper()
	ctx := context.Background()
	s := e.o.Store
	pl := plan.Plan{Goal: "second", Tasks: []taskspec.Spec{{ID: l, Title: "Task " + l, Kind: "implement", Spec: "add " + l,
		Acceptance: []string{l + " exists"}, Owns: []string{}, Size: "S"}}}
	raw, _ := json.Marshal(pl)
	g, err := s.CreateGoal(ctx, "second", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSpace(git(t, e.root, "rev-parse", "refs/remotes/origin/main"))
	id := store.TaskID(g.ID, l)
	wt := filepath.Join(t.TempDir(), l)
	name := "mill/" + id
	git(t, e.root, "worktree", "add", "-q", "-b", name, wt, base)
	head := writeCommit(t, wt, l+".txt", "x\n", "add "+l)
	if err := s.SaveBranch(ctx, store.Branch{TaskID: id, Name: name, Base: "main", BaseSHA: base, StartSHA: base,
		HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, id, store.TaskVerified)
	e.ids = append(e.ids, id)
}

// slotOrderWaiters counts the holders queued in gate_slot_waiters.
func slotOrderWaiters(t *testing.T, s *store.Store) int {
	t.Helper()
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM gate_slot_waiters`).Scan(&n); err != nil {
		t.Fatalf("count gate slot waiters: %v", err)
	}
	return n
}

func TestCombinedProbeTakesFreedSlotBeforeTaskGate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	barriers := t.TempDir()
	probeRan := filepath.Join(barriers, "probe-ran")
	taskAcquired := filepath.Join(barriers, "task-acquired")
	// The probe's gate fails when the queued task gate got a slot before it.
	checkCmd := "test ! -f " + testenv.Quote(taskAcquired) + " && touch " + testenv.Quote(probeRan)
	e := combinedSetup(t, checkCmd, []string{"a"}, nil)
	slotOrderSecondGoal(t, e, "b")
	out := &gateSlotPipelineWriter{}
	e.o.Out = out
	const maxGates = 1
	e.o.Pipeline = &pipeline.Pipeline{RestackGate: publish.RestackGate, Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Home: t.TempDir(),
		MaxParallelGates: maxGates, GateSlotPoll: gateSlotPipelinePoll}
	obs := claimObserver(t, e)

	// A task gate (its chain priority) holds the only slot.
	releaseHolder, err := e.o.Store.AcquireGateSlot(ctx, store.GateHolder{TaskID: "holder", Attempt: 1, PID: os.Getpid(), Priority: 1},
		maxGates, gateSlotPipelinePoll, func() { t.Error("the holder had to wait: a slot was left held") })
	if err != nil {
		t.Fatal(err)
	}

	// A second task gate queues behind it.
	type acquired struct {
		release  func() error
		probeRan bool
		err      error
	}
	taskDone := make(chan acquired, 1)
	taskEnded := make(chan struct{})
	taskEnd := testenv.End{What: "the queued task gate's slot request", C: taskEnded}
	go func() {
		defer close(taskEnded)
		release, err := e.o.Store.AcquireGateSlot(ctx, store.GateHolder{TaskID: "waiter", Attempt: 1, PID: os.Getpid(), Priority: 5},
			maxGates, gateSlotPipelinePoll, nil)
		a := acquired{release: release, err: err}
		if err == nil {
			_, serr := os.Stat(probeRan)
			a.probeRan = serr == nil
			if werr := os.WriteFile(taskAcquired, nil, 0o644); werr != nil {
				a.err = werr
			}
		}
		taskDone <- a
	}()
	testenv.EventuallyUntil(t, "the task gate to queue for a gate slot", func() bool {
		return slotOrderWaiters(t, e.o.Store) == 1
	}, taskEnd)

	// The combined check queues too.
	done, end := claimProbeRun(ctx, e)
	testenv.EventuallyUntil(t, "the combined probe to queue for a gate slot", func() bool {
		return slotOrderWaiters(t, e.o.Store) == 2 && strings.Contains(out.String(), "waits for a free gate slot")
	}, end)

	// While both wait, another claimer can take a branch of the queued check and leave it again.
	other := store.NewClaimer("restack")
	if err := obs.ClaimTasks(ctx, other, []string{e.ids[1]}); err != nil {
		t.Fatalf("claim %s while the combined check waits for a gate slot: %v", e.ids[1], err)
	}
	if err := obs.ReleaseClaims(ctx, other, []string{e.ids[1]}); err != nil {
		t.Fatalf("release %s: %v", e.ids[1], err)
	}

	if err := releaseHolder(); err != nil {
		t.Fatal(err)
	}
	// The task gate gets a slot only once the probe released it; receiving it first makes a
	// task gate that jumped ahead fail here instead of holding the probe's slot.
	a := testenv.ReceiveUntil(t, "the queued task gate to get a slot", taskDone, taskEnd)
	if a.err != nil {
		t.Fatalf("task gate slot: %v", a.err)
	}
	if err := a.release(); err != nil {
		t.Fatal(err)
	}
	if !a.probeRan {
		t.Fatalf("the task gate got the freed slot before the combined probe ran\n%s", out)
	}
	r := testenv.ReceiveUntil(t, "the end of the combined check", done, end)
	if r.err != nil || !r.res.Ran || !r.res.Passed {
		t.Fatalf("Combined = %+v, %v; want the probe to run green before the task gate\n%s", r.res, r.err, out)
	}
	if strings.Join(r.res.Branches, " ") != strings.Join(e.ids, " ") {
		t.Fatalf("branches = %v, want %v\n%s", r.res.Branches, e.ids, out)
	}
	if claims := claimsOn(t, obs); len(claims) != 0 {
		t.Fatalf("claims left after the check: %+v", claims)
	}
	gateSlotPipelineHold(t, e.o.Store)()
	e.assertNoThrowaway(t)
}
