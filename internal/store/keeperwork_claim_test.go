package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

var kwcAt = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

func kwcClaimer(pid int) Claimer {
	return Claimer{Owner: fmt.Sprintf("owner-%d", pid), PID: pid, Command: "run", Executable: "mill"}
}

// kwcClaim claims keeper work for c and fails the test on an error.
func kwcClaim(t *testing.T, s *Store, c Claimer, at time.Time) (KeeperWork, bool) {
	t.Helper()
	w, ok, err := s.ClaimKeeperWork(context.Background(), c, at)
	if err != nil {
		t.Fatalf("ClaimKeeperWork(%s): %v", c.Owner, err)
	}
	return w, ok
}

// kwcClaimOwner returns the owner of the claim on task, "" when it has none.
func kwcClaimOwner(t *testing.T, s *Store, task string) string {
	t.Helper()
	var owner string
	err := s.DB().QueryRow(`SELECT owner FROM task_claims WHERE task_id = ?`, task).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		t.Fatalf("read claim on %s: %v", task, err)
	}
	return owner
}

// kwcState returns the state and owner of item id.
func kwcState(t *testing.T, s *Store, id int64) (string, string) {
	t.Helper()
	var state, owner string
	if err := s.DB().QueryRow(`SELECT state, owner FROM keeper_work WHERE id = ?`, id).Scan(&state, &owner); err != nil {
		t.Fatalf("read keeper work %d: %v", id, err)
	}
	return state, owner
}

func TestKeeperWorkClaimTakesTheOldestQueuedItemAndClaimsItsTask(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a", "b")
	newer, _ := kwQueue(t, s, KeeperWorkGate, "a", kwcAt.Add(time.Minute))
	older, _ := kwQueue(t, s, KeeperWorkCIFix, "b", kwcAt)
	c := kwcClaimer(101)
	start := kwcAt.Add(time.Hour)

	w, ok := kwcClaim(t, s, c, start)
	if !ok {
		t.Fatal("ClaimKeeperWork took nothing; want the oldest queued item")
	}
	if w.ID != older || w.TaskID != "b" || w.Kind != KeeperWorkCIFix {
		t.Errorf("claimed %+v, want item %d (ci-fix on b)", w, older)
	}
	if w.State != KeeperWorkRunning || w.Owner != c.Owner || !w.StartedAt.Equal(start) {
		t.Errorf("claimed item = state %q owner %q started %v; want running, %q, %v", w.State, w.Owner, w.StartedAt, c.Owner, start)
	}
	if state, owner := kwcState(t, s, older); state != KeeperWorkRunning || owner != c.Owner {
		t.Errorf("stored item %d = %s/%s, want running/%s", older, state, owner, c.Owner)
	}
	if owner := kwcClaimOwner(t, s, "b"); owner != c.Owner {
		t.Errorf("claim on b owned by %q, want %q", owner, c.Owner)
	}
	if state, _ := kwcState(t, s, newer); state != KeeperWorkQueued {
		t.Errorf("newer item %d is %s, want still queued", newer, state)
	}

	w, ok = kwcClaim(t, s, c, start)
	if !ok || w.ID != newer {
		t.Errorf("second claim = %+v, %v; want item %d", w, ok, newer)
	}
	if _, ok := kwcClaim(t, s, c, start); ok {
		t.Error("third claim took an item; the queue holds none")
	}
}

func TestKeeperWorkClaimSkipsAnItemWhoseTaskALiveClaimerHolds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, map[int]bool{}, "a", "b")
	held, _ := kwQueue(t, s, KeeperWorkGate, "a", kwcAt)
	free, _ := kwQueue(t, s, KeeperWorkGate, "b", kwcAt.Add(time.Minute))
	other := kwcClaimer(201)
	if err := s.ClaimTasks(ctx, other, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	c := kwcClaimer(101)

	w, ok := kwcClaim(t, s, c, kwcAt)
	if !ok || w.ID != free {
		t.Fatalf("claimed %+v, %v; want item %d on b", w, ok, free)
	}
	if state, _ := kwcState(t, s, held); state != KeeperWorkQueued {
		t.Errorf("item %d on a claimed by a live claimer is %s, want queued", held, state)
	}
	if owner := kwcClaimOwner(t, s, "a"); owner != other.Owner {
		t.Errorf("claim on a owned by %q, want still %q", owner, other.Owner)
	}
	if _, ok := kwcClaim(t, s, c, kwcAt); ok {
		t.Error("took the item of a task a live claimer holds")
	}
}

func TestKeeperWorkClaimTakesOverTheTaskClaimOfADeadClaimer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, map[int]bool{201: true}, "a")
	id, _ := kwQueue(t, s, KeeperWorkGate, "a", kwcAt)
	if err := s.ClaimTasks(ctx, kwcClaimer(201), []string{"a"}); err != nil {
		t.Fatal(err)
	}
	c := kwcClaimer(101)
	w, ok := kwcClaim(t, s, c, kwcAt)
	if !ok || w.ID != id {
		t.Fatalf("claimed %+v, %v; want item %d", w, ok, id)
	}
	if owner := kwcClaimOwner(t, s, "a"); owner != c.Owner {
		t.Errorf("claim on a owned by %q, want %q", owner, c.Owner)
	}
}

func TestKeeperWorkClaimQueuesAgainTheItemOfADeadProcess(t *testing.T) {
	t.Parallel()
	dead := map[int]bool{}
	s := claimStore(t, dead, "a", "b")
	crashed, live := kwcClaimer(201), kwcClaimer(202)
	deadItem, _ := kwQueue(t, s, KeeperWorkGate, "a", kwcAt)
	liveItem, _ := kwQueue(t, s, KeeperWorkGate, "b", kwcAt.Add(time.Minute))
	if w, ok := kwcClaim(t, s, crashed, kwcAt); !ok || w.ID != deadItem {
		t.Fatalf("crashed claimer took %+v, %v; want item %d", w, ok, deadItem)
	}
	if w, ok := kwcClaim(t, s, live, kwcAt); !ok || w.ID != liveItem {
		t.Fatalf("live claimer took %+v, %v; want item %d", w, ok, liveItem)
	}
	dead[201] = true // the process of crashed dies with its item running

	c := kwcClaimer(101)
	start := kwcAt.Add(time.Hour)
	w, ok := kwcClaim(t, s, c, start)
	if !ok || w.ID != deadItem {
		t.Fatalf("claimed %+v, %v; want item %d left by the dead process", w, ok, deadItem)
	}
	if w.Owner != c.Owner || w.State != KeeperWorkRunning || !w.StartedAt.Equal(start) {
		t.Errorf("claimed item = %+v; want running for %s from %v", w, c.Owner, start)
	}
	if owner := kwcClaimOwner(t, s, "a"); owner != c.Owner {
		t.Errorf("claim on a owned by %q, want %q", owner, c.Owner)
	}
	if state, owner := kwcState(t, s, liveItem); state != KeeperWorkRunning || owner != live.Owner {
		t.Errorf("item %d of the live process = %s/%s, want running/%s", liveItem, state, owner, live.Owner)
	}
	if _, ok := kwcClaim(t, s, c, start); ok {
		t.Error("took the item a live process runs")
	}
}

func TestKeeperWorkClaimQueuesAgainARunningItemWhoseOwnerHoldsNoClaim(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a")
	id, _ := kwQueue(t, s, KeeperWorkGate, "a", kwcAt)
	kwStart(t, s, id, "vanished", kwcAt)
	c := kwcClaimer(101)
	w, ok := kwcClaim(t, s, c, kwcAt)
	if !ok || w.ID != id || w.Owner != c.Owner {
		t.Fatalf("claimed %+v, %v; want item %d for %s", w, ok, id, c.Owner)
	}
}

func TestKeeperWorkClaimLeavesNothingQueuedAfterARequeueWhenTheTaskIsBusy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, map[int]bool{201: true}, "a")
	id, _ := kwQueue(t, s, KeeperWorkGate, "a", kwcAt)
	if _, ok := kwcClaim(t, s, kwcClaimer(201), kwcAt); !ok {
		t.Fatal("dead claimer took nothing")
	}
	live := kwcClaimer(202)
	// The task claim of the dead process is taken over by a live one, then the item is claimed.
	if err := s.ClaimTasks(ctx, live, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := kwcClaim(t, s, kwcClaimer(101), kwcAt); ok {
		t.Error("took an item whose task a live claimer holds")
	}
	if state, owner := kwcState(t, s, id); state != KeeperWorkQueued || owner != "" {
		t.Errorf("item %d = %s/%q, want queued again with no owner", id, state, owner)
	}
}

func TestKeeperWorkClaimConcurrentClaimersNeverShareAnItem(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	var stores []*Store
	for i := 0; i < 2; i++ {
		s, err := Open(ctx, path, Options{ClaimAlive: func(TaskClaim) (bool, error) { return true, nil }})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { s.Close() })
		stores = append(stores, s)
	}
	const rounds = 20
	tasks := []string{"a", "b", "c"}
	for _, id := range tasks {
		if err := stores[0].CreateTask(ctx, spec(id)); err != nil {
			t.Fatal(err)
		}
	}
	claimers := []Claimer{kwcClaimer(101), kwcClaimer(102)}
	for r := 0; r < rounds; r++ {
		// One item on each of tasks[:n]: with n = 1 only one claimer gets it.
		n := r%len(tasks) + 1
		for i, task := range tasks[:n] {
			if _, queued, err := stores[0].QueueKeeperWork(ctx, KeeperWorkGate, task, "r", kwcAt.Add(time.Duration(i)*time.Second)); err != nil || !queued {
				t.Fatalf("round %d: queue on %s: %v, %v", r, task, queued, err)
			}
		}
		start := make(chan struct{})
		type result struct {
			w   KeeperWork
			ok  bool
			err error
		}
		results := make([]result, len(claimers))
		var wg sync.WaitGroup
		for i := range claimers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				w, ok, err := stores[i].ClaimKeeperWork(ctx, claimers[i], kwcAt)
				results[i] = result{w, ok, err}
			}()
		}
		close(start)
		wg.Wait()
		got := 0
		for i, res := range results {
			if res.err != nil {
				t.Fatalf("round %d: claimer %d: %v", r, i, res.err)
			}
			if res.ok {
				got++
				if res.w.Owner != claimers[i].Owner {
					t.Errorf("round %d: claimer %d got %+v owned by another", r, i, res.w)
				}
			}
		}
		if results[0].ok && results[1].ok && results[0].w.ID == results[1].w.ID {
			t.Fatalf("round %d: both claimers got item %d", r, results[0].w.ID)
		}
		if want := min(n, len(claimers)); got != want {
			t.Errorf("round %d: %d claimers took an item, want %d", r, got, want)
		}
		// Finish everything claimed and drain what is left, releasing the claims.
		for i, res := range results {
			if res.ok {
				if err := stores[i].FinishKeeperWork(ctx, res.w.ID, KeeperWorkDone, "", kwcAt); err != nil {
					t.Fatal(err)
				}
			}
		}
		for {
			w, ok, err := stores[0].ClaimKeeperWork(ctx, claimers[0], kwcAt)
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				break
			}
			if err := stores[0].FinishKeeperWork(ctx, w.ID, KeeperWorkDone, "", kwcAt); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestKeeperWorkClaimFinishReleasesTheTaskClaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a")
	id, _ := kwQueue(t, s, KeeperWorkCIFix, "a", kwcAt)
	c := kwcClaimer(101)
	if _, ok := kwcClaim(t, s, c, kwcAt); !ok {
		t.Fatal("took nothing")
	}
	if owner := kwcClaimOwner(t, s, "a"); owner != c.Owner {
		t.Fatalf("claim on a owned by %q, want %q", owner, c.Owner)
	}
	if err := s.FinishKeeperWork(ctx, id, KeeperWorkFailed, "ci still red", kwcAt); err != nil {
		t.Fatalf("FinishKeeperWork: %v", err)
	}
	if owner := kwcClaimOwner(t, s, "a"); owner != "" {
		t.Errorf("claim on a still owned by %q after finishing, want released", owner)
	}
	if state, _ := kwcState(t, s, id); state != KeeperWorkFailed {
		t.Errorf("item %d is %s, want failed", id, state)
	}
	// Another claimer can claim the task now.
	if err := s.ClaimTasks(ctx, kwcClaimer(202), []string{"a"}); err != nil {
		t.Errorf("ClaimTasks after finishing: %v", err)
	}
}
