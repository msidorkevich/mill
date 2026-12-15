package store

import (
	"context"
	"os"
	"strconv"
	"testing"
)

// ofEarlierProcess returns c as an earlier process with this process's pid made it: the
// owner holds the pid and other nonces.
func ofEarlierProcess(c Claimer) Claimer {
	c.Owner = strconv.Itoa(os.Getpid()) + "-" + claimNonce() + "-" + claimNonce()
	return c
}

// The command line of this process names no mill subcommand, as that of a test binary: the
// claimers' commands fall back to their roles, which the command line never shows.
func TestClaimOfAnotherClaimerOfThisProcessIsAlive(t *testing.T) {
	ctx := context.Background()
	args := []string{"/x/cli.test", "-test.v"}
	ps := &batchPSHook{cmds: map[int]string{os.Getpid(): "/x/cli.test -test.v"}}
	s := batchPSStore(t, ps, "a")
	holder, rival := NewClaimerFor("run", args), NewClaimerFor("run-sync", args)
	if err := s.ClaimTasks(ctx, holder, []string{"a"}); err != nil {
		t.Fatalf("ClaimTasks: %v", err)
	}

	err := s.ClaimTasks(ctx, rival, []string{"a"})
	wantBusy(t, err, "a", "claimed by mill run (pid "+strconv.Itoa(os.Getpid())+")")
	if owner := claimOwner(t, s, "a"); owner != holder.Owner {
		t.Errorf("claim on a owned by %q, want still %q", owner, holder.Owner)
	}
	claimed, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatalf("ClaimedTasks: %v", err)
	}
	if claimed["a"].Owner != holder.Owner {
		t.Errorf("ClaimedTasks = %v, want a held by %s", claimed, holder.Owner)
	}

	if err := s.ReleaseClaims(ctx, holder, []string{"a"}); err != nil {
		t.Fatalf("ReleaseClaims: %v", err)
	}
	if err := s.ClaimTasks(ctx, rival, []string{"a"}); err != nil {
		t.Errorf("ClaimTasks once the holder released it: %v", err)
	}
}

func TestClaimOfEarlierProcessWithThisPidIsDead(t *testing.T) {
	ctx := context.Background()
	// This process is `mill tui`; a `mill run` that had its pid left a claim.
	s := batchPSStore(t, &batchPSHook{cmds: map[int]string{os.Getpid(): "/x/mill tui"}}, "a")
	earlier := ofEarlierProcess(NewClaimerFor("run", millRunArgs))
	if err := s.ClaimTasks(ctx, earlier, []string{"a"}); err != nil {
		t.Fatalf("ClaimTasks: %v", err)
	}
	claimed, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatalf("ClaimedTasks: %v", err)
	}
	if _, ok := claimed["a"]; ok {
		t.Errorf("ClaimedTasks = %v, want the claim of the earlier process judged dead", claimed)
	}
	next := NewClaimerFor("tui", []string{"/x/mill", "tui"})
	if err := s.ClaimTasks(ctx, next, []string{"a"}); err != nil {
		t.Fatalf("ClaimTasks over the earlier process's claim: %v", err)
	}
	if owner := claimOwner(t, s, "a"); owner != next.Owner {
		t.Errorf("claim on a owned by %q, want %q", owner, next.Owner)
	}
}
