package store

import (
	"context"
	"testing"
)

func wantGateWaitingForLoad(t *testing.T, s *Store, want bool) {
	t.Helper()
	got, err := s.GateWaitingForLoad(context.Background())
	if err != nil {
		t.Fatalf("GateWaitingForLoad: %v", err)
	}
	if got != want {
		t.Fatalf("GateWaitingForLoad = %v, want %v", got, want)
	}
}

func TestGateWaitingForLoadSeesLiveClaimActivity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a", "b")
	wantGateWaitingForLoad(t, s, false)
	c := Claimer{Owner: "o1", PID: 101, Command: "keep", Executable: "mill"}
	if err := s.ClaimTasks(ctx, c, []string{"a", "b"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetClaimActivity(ctx, c, "a", PhaseGate); err != nil {
		t.Fatal(err)
	}
	wantGateWaitingForLoad(t, s, false)
	if err := s.SetClaimActivity(ctx, c, "b", PhaseLoadWait); err != nil {
		t.Fatal(err)
	}
	wantGateWaitingForLoad(t, s, true)
	if err := s.SetClaimActivity(ctx, c, "b", PhaseGate); err != nil {
		t.Fatal(err)
	}
	wantGateWaitingForLoad(t, s, false)
}

func TestGateWaitingForLoadSeesRunningPhaseUnderLiveClaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a", "b")
	// A task in the phase but with no claim at all does not count.
	if err := s.SetTaskStatus(ctx, "b", TaskRunning, PhaseLoadWait, ""); err != nil {
		t.Fatal(err)
	}
	wantGateWaitingForLoad(t, s, false)
	c := Claimer{Owner: "o1", PID: 101, Command: "run", Executable: "mill"}
	if err := s.ClaimTasks(ctx, c, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, "a", TaskRunning, PhaseLoadWait, ""); err != nil {
		t.Fatal(err)
	}
	wantGateWaitingForLoad(t, s, true)
	if err := s.SetTaskStatus(ctx, "a", TaskRunning, PhaseGate, ""); err != nil {
		t.Fatal(err)
	}
	wantGateWaitingForLoad(t, s, false)
}

func TestGateWaitingForLoadIgnoresDeadClaims(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, map[int]bool{202: true}, "a", "b")
	dead := Claimer{Owner: "o2", PID: 202, Command: "keep", Executable: "mill"}
	if err := s.ClaimTasks(ctx, dead, []string{"a", "b"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetClaimActivity(ctx, dead, "a", PhaseLoadWait); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, "b", TaskRunning, PhaseLoadWait, ""); err != nil {
		t.Fatal(err)
	}
	wantGateWaitingForLoad(t, s, false)
}
