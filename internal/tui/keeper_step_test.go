package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

func TestDashboardKeeperStepShowsStepWaitsOnAndAge(t *testing.T) {
	t.Parallel()
	fx := tklSetup(t)
	ctx := context.Background()
	id := fx.tklWatch(t, "w1", "g1", fx.now)
	if err := fx.s.SetKeeperWatchStep(ctx, id, "combined check", "load (109.0 > 16)", fx.now); err != nil {
		t.Fatal(err)
	}
	m := fx.tklOpen(t, nil)
	fx.tklTick(4 * time.Minute)
	tklWant(t, m, "keeper: combined check, waiting on load (109.0 > 16) for 4m")
}

func TestDashboardKeeperStepWithoutWaitShowsStepAndAge(t *testing.T) {
	t.Parallel()
	fx := tklSetup(t)
	id := fx.tklWatch(t, "w1", "g1", fx.now)
	if err := fx.s.SetKeeperWatchStep(context.Background(), id, "polling CI", "", fx.now); err != nil {
		t.Fatal(err)
	}
	m := fx.tklOpen(t, nil)
	fx.tklTick(40 * time.Second)
	tklWant(t, m, "keeper: polling CI for 40s")
}

func TestDashboardKeeperStepAbsentKeepsTheUsualLine(t *testing.T) {
	t.Parallel()
	fx := tklSetup(t)
	fx.tklWatch(t, "w1", "g1", fx.now)
	m := fx.tklOpen(t, nil)
	tklWant(t, m, "keeper: watching, first pass starting")
}

func TestDashboardKeeperStepListsQueuedAndRunningWork(t *testing.T) {
	t.Parallel()
	fx := tklSetup(t)
	ctx := context.Background()
	if _, _, err := fx.s.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandCIFix, TaskID: "g1/a", Reason: "CI failed"}, fx.now); err != nil {
		t.Fatal(err)
	}
	c := store.Claimer{Owner: "worker", PID: 4242, Command: "run", Executable: "mill"}
	if _, ok, err := fx.s.ClaimCommand(ctx, c, fx.now); err != nil || !ok {
		t.Fatalf("claim keeper work: ok=%v err=%v", ok, err)
	}
	if _, _, err := fx.s.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandKeeperGate, TaskID: "g1/c", Reason: ""}, fx.now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fx.s.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandKeeperGate, TaskID: "g2/d", Reason: ""}, fx.now); err != nil {
		t.Fatal(err)
	}
	m := fx.tklOpen(t, nil)
	fx.tklTick(2 * time.Minute)
	screen := strings.Join(dashLines(m), "\n")
	for _, want := range []string{
		"keeper work: ci-fix g1/a, running for 2m: CI failed",
		"keeper work: keeper-gate g1/c, queued for 2m",
	} {
		if !strings.Contains(screen, want) {
			t.Errorf("dashboard lacks %q:\n%s", want, screen)
		}
	}
	if strings.Contains(screen, "g2/d, queued") {
		t.Errorf("dashboard lists work of another goal:\n%s", screen)
	}
}
