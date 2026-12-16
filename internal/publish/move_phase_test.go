package publish

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/sysload"
)

// gmpClaim reads the claim of t1.
func gmpClaim(t *testing.T, s *store.Store) store.TaskClaim {
	t.Helper()
	claims, err := s.ClaimedTasks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	c, ok := claims["t1"]
	if !ok {
		t.Fatal("t1 holds no claim")
	}
	return c
}

// gmpWait polls until ok holds.
func gmpWait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func gmpExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// gmpGate runs a gate of the claimed task t1 behind a held slot, with the move phase start,
// and returns the claim while it waits for the slot and while the gate command runs.
func gmpGate(t *testing.T, start string) (waiting, running store.TaskClaim, runs string) {
	t.Helper()
	ctx := context.Background()
	o, tk, br, _, _ := gateReuseFixture(t)
	dir := t.TempDir()
	started, proceed := filepath.Join(dir, "started"), filepath.Join(dir, "proceed")
	o.Cfg.CheckCmd = "touch '" + started + "'; while [ ! -f '" + proceed + "' ]; do sleep 0.01; done"
	o.Out = io.Discard
	if err := o.Store.ClaimTasks(ctx, store.NewClaimer("sync"), []string{"t1"}); err != nil {
		t.Fatal(err)
	}
	if err := o.Store.SetMovePhase(ctx, "t1", start, ""); err != nil {
		t.Fatal(err)
	}
	release, err := o.Store.AcquireGateSlot(ctx, store.GateHolder{TaskID: "other", PID: os.Getpid()}, 1, time.Millisecond, nil)
	if err != nil {
		t.Fatal(err)
	}
	o.MaxParallelGates, o.GateSlotPoll = 1, time.Millisecond
	done := make(chan error, 1)
	go func() {
		_, err := GateAtHead(ctx, o, tk, br, "sync")
		done <- err
	}()
	// The gate command ends on its own if the test fails, so the goroutine does too.
	defer func() {
		if err := os.WriteFile(proceed, nil, 0o644); err != nil {
			t.Error(err)
		}
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	gmpWait(t, "the slot wait", func() bool {
		cur, err := o.Store.GetTask(ctx, "t1")
		if err != nil {
			t.Fatal(err)
		}
		c := gmpClaim(t, o.Store)
		// The task phase is set just before the move phase.
		return cur.Phase == store.PhaseGateWait && (start == "" || c.MovePhase != start)
	})
	waiting = gmpClaim(t, o.Store)
	if err := release(); err != nil {
		t.Fatal(err)
	}
	gmpWait(t, "the gate command", func() bool { return gmpExists(started) })
	running = gmpClaim(t, o.Store)
	return waiting, running, o.Paths.Runs
}

func TestMovePhaseFollowsAGateThroughTheSlotWait(t *testing.T) {
	t.Parallel()
	waiting, running, runs := gmpGate(t, store.MovePhaseRebasing("main"))
	if waiting.MovePhase != store.MovePhaseWaitingForSlot || waiting.MoveLogDir != "" {
		t.Errorf("while waiting: phase %q, log dir %q", waiting.MovePhase, waiting.MoveLogDir)
	}
	if want := filepath.Join(runs, "t1", "sync"); running.MovePhase != store.MovePhaseGating || running.MoveLogDir != want {
		t.Errorf("while running: phase %q, log dir %q; want %q, %q", running.MovePhase, running.MoveLogDir, store.MovePhaseGating, want)
	}
}

func TestMovePhaseIsNotStartedByAGate(t *testing.T) {
	t.Parallel()
	waiting, running, _ := gmpGate(t, "")
	for _, c := range []store.TaskClaim{waiting, running} {
		if c.MovePhase != "" || c.MoveLogDir != "" {
			t.Errorf("phase %q, log dir %q, want none", c.MovePhase, c.MoveLogDir)
		}
	}
}

// gmpOnLoad calls seen for the progress line of a load wait.
type gmpOnLoad struct{ seen func() }

func (w gmpOnLoad) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "waiting for load") {
		w.seen()
	}
	return len(p), nil
}

func TestMovePhaseIsGatingWhileTheGateWaitsForTheLoad(t *testing.T) {
	t.Setenv(config.MaxLoadEnv, "")
	ctx := context.Background()
	o, tk, br, _, _ := gateReuseFixture(t)
	maxLoad := 2.0
	o.Cfg.GateMaxLoad = &maxLoad
	o.Cfg.GateLoadWait = config.Duration{Duration: time.Minute}
	fake := sysload.NewFake(0, sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30}, 4)
	fake.Loads = []float64{9, 1}
	o.LoadProbe, o.LoadPoll = fake, time.Millisecond
	if err := o.Store.ClaimTasks(ctx, store.NewClaimer("sync"), []string{"t1"}); err != nil {
		t.Fatal(err)
	}
	if err := o.Store.SetMovePhase(ctx, "t1", store.MovePhaseRebasing("main"), ""); err != nil {
		t.Fatal(err)
	}
	var during store.TaskClaim
	o.Out = gmpOnLoad{seen: func() { during = gmpClaim(t, o.Store) }}
	if _, err := GateAtHead(ctx, o, tk, br, "sync"); err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(o.Paths.Runs, "t1", "sync"); during.MovePhase != store.MovePhaseGating || during.MoveLogDir != want {
		t.Errorf("while waiting for load: phase %q, log dir %q", during.MovePhase, during.MoveLogDir)
	}
}
