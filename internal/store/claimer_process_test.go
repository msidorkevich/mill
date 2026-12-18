package store

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
)

// millRunArgs are the arguments of a `mill run g81` process.
var millRunArgs = []string{"/x/mill", "run", "g81"}

// millRunPS is a fake ps reporting this test process as `/x/mill run g81`.
func millRunPS() *batchPSHook {
	return &batchPSHook{cmds: map[int]string{os.Getpid(): "/x/mill run g81"}}
}

func TestClaimerLivenessFollowsProcessSubcommandNotRole(t *testing.T) {
	ctx := context.Background()
	for _, role := range []string{"keep", "mergewatch", "sync"} {
		t.Run(role, func(t *testing.T) {
			s := batchPSStore(t, millRunPS(), "a")
			holder := NewClaimerFor(role, millRunArgs)
			if holder.Command != "run" || holder.Role != role || holder.Executable != "/x/mill" {
				t.Fatalf("claimer command, role, executable = %q, %q, %q; want %q, %q, %q",
					holder.Command, holder.Role, holder.Executable, "run", role, "/x/mill")
			}
			if err := s.ClaimTasks(ctx, holder, []string{"a"}); err != nil {
				t.Fatalf("ClaimTasks: %v", err)
			}
			claimed, err := s.ClaimedTasks(ctx)
			if err != nil {
				t.Fatalf("ClaimedTasks: %v", err)
			}
			if c, ok := claimed["a"]; !ok || c.Owner != holder.Owner {
				t.Fatalf("ClaimedTasks = %v; want a held live by %s", claimed, holder.Owner)
			}

			other := NewClaimerFor("run", millRunArgs)
			err = s.ClaimTasks(ctx, other, []string{"a"})
			pid := strconv.Itoa(os.Getpid())
			wantBusy(t, err, "a", "claimed by mill run (pid "+pid+")")
			if owner := claimOwner(t, s, "a"); owner != holder.Owner {
				t.Fatalf("claim on a owned by %q, want %q", owner, holder.Owner)
			}

			activity := role + ": combined check"
			if err := s.SetClaimActivity(ctx, holder, "a", activity); err != nil {
				t.Fatalf("SetClaimActivity: %v", err)
			}
			err = s.ClaimTasks(ctx, other, []string{"a"})
			wantBusy(t, err, "a", "claimed by mill run (pid "+pid+"): "+activity)
			if owner := claimOwner(t, s, "a"); owner != holder.Owner {
				t.Fatalf("claim on a owned by %q after the second attempt, want %q", owner, holder.Owner)
			}
		})
	}
}

func TestClaimInsideMillRunOfGoneProcessIsTakenOver(t *testing.T) {
	ctx := context.Background()
	ps := millRunPS()
	s := batchPSStore(t, ps, "a")
	holder := ofEarlierProcess(NewClaimerFor("keep", millRunArgs))
	if err := s.ClaimTasks(ctx, holder, []string{"a"}); err != nil {
		t.Fatalf("ClaimTasks: %v", err)
	}

	// The holding process is gone: ps no longer lists its pid.
	ps.mu.Lock()
	ps.cmds = map[int]string{}
	ps.mu.Unlock()

	claimed, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatalf("ClaimedTasks: %v", err)
	}
	if _, ok := claimed["a"]; ok {
		t.Fatalf("ClaimedTasks = %v; want the claim of a gone process judged dead", claimed)
	}
	next := NewClaimerFor("run", millRunArgs)
	if err := s.ClaimTasks(ctx, next, []string{"a"}); err != nil {
		t.Fatalf("ClaimTasks over a gone holder: %v", err)
	}
	if owner := claimOwner(t, s, "a"); owner != next.Owner {
		t.Fatalf("claim on a owned by %q, want the new claimer %q", owner, next.Owner)
	}
}

func TestOlderKeepClaimUnderMillRunStaysDead(t *testing.T) {
	ctx := context.Background()
	s := batchPSStore(t, millRunPS(), "a")
	// An older binary stored the role as the command: "keep" under a `mill run` process.
	older := ofEarlierProcess(NewClaimerFor("keep", []string{"/x/mill"}))
	if older.Command != "keep" {
		t.Fatalf("older claimer command = %q, want %q", older.Command, "keep")
	}
	if err := s.ClaimTasks(ctx, older, []string{"a"}); err != nil {
		t.Fatalf("ClaimTasks: %v", err)
	}
	claimed, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatalf("ClaimedTasks: %v", err)
	}
	if _, ok := claimed["a"]; ok {
		t.Fatalf("ClaimedTasks = %v; want a claim with command keep under `mill run` judged dead", claimed)
	}
	next := NewClaimerFor("run", millRunArgs)
	if err := s.ClaimTasks(ctx, next, []string{"a"}); err != nil {
		t.Fatalf("ClaimTasks over an older keep claim: %v", err)
	}
	if owner := claimOwner(t, s, "a"); owner != next.Owner {
		t.Fatalf("claim on a owned by %q, want %q", owner, next.Owner)
	}
}

func TestGateSlotHeldByMillRunIsAlive(t *testing.T) {
	s := batchPSStore(t, millRunPS())
	holder := GateHolder{TaskID: "t1", Attempt: 1, PID: os.Getpid(), Executable: "/x/mill", Command: millSubcommand(millRunArgs)}
	release := gateSlotAcquire(t, s, holder, 1, nil)
	defer release()

	second := holder
	second.TaskID = "t2"
	// onWait runs only after a poll judged the holder alive; cancelling there ends the wait.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waited := false
	_, err := s.AcquireGateSlot(ctx, second, 1, gateSlotPoll, func() { waited = true; cancel() })
	if !errors.Is(err, context.Canceled) || !waited {
		t.Fatalf("AcquireGateSlot = %v (waited %v), want to wait until cancelled", err, waited)
	}
	var task string
	if err := s.DB().QueryRow(`SELECT task_id FROM gate_slots`).Scan(&task); err != nil {
		t.Fatalf("read gate slot: %v", err)
	}
	if n := gateSlotCount(t, s); n != 1 || task != "t1" {
		t.Fatalf("gate slots = %d held by %q, want 1 held by t1", n, task)
	}
}

func TestNewClaimerForFallsBackToRole(t *testing.T) {
	c := NewClaimerFor("keep", []string{"/x/mill", "--verbose", "-v"})
	if c.Command != "keep" || c.Role != "keep" || c.Executable != "/x/mill" {
		t.Fatalf("claimer command, role, executable = %q, %q, %q; want %q, %q, %q",
			c.Command, c.Role, c.Executable, "keep", "keep", "/x/mill")
	}
	if c.PID != os.Getpid() || !strings.HasPrefix(c.Owner, strconv.Itoa(os.Getpid())+"-") {
		t.Fatalf("claimer pid, owner = %d, %q; want this process", c.PID, c.Owner)
	}
	empty := NewClaimerFor("sync", nil)
	if empty.Command != "sync" || empty.Executable != "" {
		t.Fatalf("claimer with no args: command, executable = %q, %q; want %q, %q", empty.Command, empty.Executable, "sync", "")
	}
}

func TestNewClaimerMatchesNewClaimerForOSArgs(t *testing.T) {
	got, want := NewClaimer("keep"), NewClaimerFor("keep", os.Args)
	if got.Owner == want.Owner {
		t.Fatalf("two claimers share owner %q, want unique owners", got.Owner)
	}
	got.Owner, want.Owner = "", ""
	if got != want {
		t.Fatalf("NewClaimer = %+v, want %+v", got, want)
	}
}

// claimOwner returns the owner of the stored claim on task id.
func claimOwner(t *testing.T, s *Store, id string) string {
	t.Helper()
	var owner string
	if err := s.DB().QueryRow(`SELECT owner FROM task_claims WHERE task_id = ?`, id).Scan(&owner); err != nil {
		t.Fatalf("read claim on %s: %v", id, err)
	}
	return owner
}
