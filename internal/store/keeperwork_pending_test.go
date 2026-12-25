package store

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"
)

// kwpRow returns claimed_at, started_at (each "" when NULL) and waiting of item id.
func kwpRow(t *testing.T, s *Store, id int64) (claimed, started, waiting string) {
	t.Helper()
	if err := s.DB().QueryRow(`SELECT COALESCE(claimed_at, ''), COALESCE(started_at, ''), waiting
		FROM keeper_work WHERE id = ?`, id).Scan(&claimed, &started, &waiting); err != nil {
		t.Fatalf("read keeper work %d: %v", id, err)
	}
	return claimed, started, waiting
}

func TestKeeperWorkClaimPendingSetsTheClaimButNotTheStart(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a")
	id, _ := kwQueue(t, s, KeeperWorkGate, "a", kwcAt)
	c := kwcClaimer(101)
	at := kwcAt.Add(time.Hour)
	w, ok, err := s.ClaimKeeperWorkPending(context.Background(), c, at)
	if err != nil || !ok || w.ID != id {
		t.Fatalf("ClaimKeeperWorkPending = %+v, %v, %v; want item %d", w, ok, err, id)
	}
	if w.State != KeeperWorkRunning || w.Owner != c.Owner || !w.ClaimedAt.Equal(at) || !w.StartedAt.IsZero() {
		t.Errorf("claimed item = %+v; want running for %s, claimed %v, not started", w, c.Owner, at)
	}
	if owner := kwcClaimOwner(t, s, "a"); owner != c.Owner {
		t.Errorf("claim on a owned by %q, want %q", owner, c.Owner)
	}
	if _, started, _ := kwpRow(t, s, id); started != "" {
		t.Errorf("stored started_at = %q, want NULL", started)
	}
}

func TestKeeperWorkClaimSetsBothTheClaimAndTheStart(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a")
	kwQueue(t, s, KeeperWorkGate, "a", kwcAt)
	at := kwcAt.Add(time.Hour)
	w, ok := kwcClaim(t, s, kwcClaimer(101), at)
	if !ok || !w.ClaimedAt.Equal(at) || !w.StartedAt.Equal(at) {
		t.Errorf("claimed %+v, %v; want claimed and started at %v", w, ok, at)
	}
}

func TestKeeperWorkStartSetsTheStartAndClearsWaiting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a")
	id, _ := kwQueue(t, s, KeeperWorkGate, "a", kwcAt)
	c := kwcClaimer(101)
	if _, ok, err := s.ClaimKeeperWorkPending(ctx, c, kwcAt); err != nil || !ok {
		t.Fatalf("ClaimKeeperWorkPending = %v, %v", ok, err)
	}
	if err := s.SetKeeperWorkWaiting(ctx, id, c.Owner, "a gate slot"); err != nil {
		t.Fatal(err)
	}
	start := kwcAt.Add(5 * time.Minute)
	if err := s.StartKeeperWork(ctx, id, c.Owner, start); err != nil {
		t.Fatal(err)
	}
	ws, err := s.KeeperWorkQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 1 || !ws[0].StartedAt.Equal(start) || !ws[0].ClaimedAt.Equal(kwcAt) || ws[0].Waiting != "" {
		t.Errorf("queue = %+v; want the item claimed %v, started %v, waiting on nothing", ws, kwcAt, start)
	}
}

func TestKeeperWorkStartRejectsAnItemNotRunningForTheOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a", "b")
	queued, _ := kwQueue(t, s, KeeperWorkGate, "a", kwcAt)
	running, _ := kwQueue(t, s, KeeperWorkGate, "b", kwcAt.Add(time.Minute))
	kwStart(t, s, running, "other", kwcAt)
	for _, tc := range []struct {
		id    int64
		owner string
	}{{queued, "me"}, {running, "me"}, {9999, "me"}} {
		err := s.StartKeeperWork(ctx, tc.id, tc.owner, kwcAt)
		if err == nil || !strings.Contains(err.Error(), "keeper work "+strconv.FormatInt(tc.id, 10)) {
			t.Errorf("StartKeeperWork(%d, %s) error = %v; want one naming the item", tc.id, tc.owner, err)
		}
		if err := s.SetKeeperWorkWaiting(ctx, tc.id, tc.owner, "x"); err == nil {
			t.Errorf("SetKeeperWorkWaiting(%d, %s) succeeded; want an error", tc.id, tc.owner)
		}
	}
	if _, started, _ := kwpRow(t, s, queued); started != "" {
		t.Errorf("queued item started_at = %q, want NULL", started)
	}
}

func TestKeeperWorkWaitingNoteIsReadBackByTheQueue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a")
	id, _ := kwQueue(t, s, KeeperWorkCIFix, "a", kwcAt)
	c := kwcClaimer(101)
	if _, ok, err := s.ClaimKeeperWorkPending(ctx, c, kwcAt); err != nil || !ok {
		t.Fatalf("ClaimKeeperWorkPending = %v, %v", ok, err)
	}
	if err := s.SetKeeperWorkWaiting(ctx, id, c.Owner, "a battery slot"); err != nil {
		t.Fatal(err)
	}
	ws, err := s.KeeperWorkQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 1 || ws[0].Waiting != "a battery slot" || !ws[0].StartedAt.IsZero() {
		t.Errorf("queue = %+v; want the item waiting on a battery slot, not started", ws)
	}
}

func TestKeeperWorkRequeueResetsClaimStartAndWaiting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a")
	id, _ := kwQueue(t, s, KeeperWorkGate, "a", kwcAt)
	c := kwcClaimer(101)
	if _, ok, err := s.ClaimKeeperWorkPending(ctx, c, kwcAt); err != nil || !ok {
		t.Fatalf("ClaimKeeperWorkPending = %v, %v", ok, err)
	}
	if err := s.StartKeeperWork(ctx, id, c.Owner, kwcAt); err != nil {
		t.Fatal(err)
	}
	if err := s.SetKeeperWorkWaiting(ctx, id, c.Owner, "a gate slot"); err != nil {
		t.Fatal(err)
	}
	if err := s.RequeueKeeperWork(ctx, id); err != nil {
		t.Fatal(err)
	}
	if claimed, started, waiting := kwpRow(t, s, id); claimed != "" || started != "" || waiting != "" {
		t.Errorf("requeued item claimed_at %q started_at %q waiting %q; want all reset", claimed, started, waiting)
	}
}

func TestKeeperWorkClaimRecoveryOfADeadOwnerResetsClaimStartAndWaiting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dead := map[int]bool{}
	s := claimStore(t, dead, "a", "b")
	id, _ := kwQueue(t, s, KeeperWorkGate, "a", kwcAt)
	crashed := kwcClaimer(201)
	if _, ok, err := s.ClaimKeeperWorkPending(ctx, crashed, kwcAt); err != nil || !ok {
		t.Fatalf("ClaimKeeperWorkPending = %v, %v", ok, err)
	}
	if err := s.SetKeeperWorkWaiting(ctx, id, crashed.Owner, "a gate slot"); err != nil {
		t.Fatal(err)
	}
	dead[201] = true
	// A live claimer takes the task over, so the recovered item stays queued and its reset
	// row can be read.
	if err := s.ClaimTasks(ctx, kwcClaimer(301), []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := kwcClaim(t, s, kwcClaimer(101), kwcAt.Add(time.Hour)); ok {
		t.Fatal("took the item whose task a live claimer holds")
	}
	if state, owner := kwcState(t, s, id); state != KeeperWorkQueued || owner != "" {
		t.Fatalf("item %d = %s/%s, want queued with no owner", id, state, owner)
	}
	if claimed, started, waiting := kwpRow(t, s, id); claimed != "" || started != "" || waiting != "" {
		t.Errorf("recovered item claimed_at %q started_at %q waiting %q; want all reset", claimed, started, waiting)
	}
}
