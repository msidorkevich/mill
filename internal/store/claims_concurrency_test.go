package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	claimsConcWorkers    = 16
	claimsConcIterations = 20
	claimsConcStores     = 4
)

var claimsConcTasks = []string{"t0", "t1", "t2", "t3"}

// claimsConcDead reports whether worker g plays a mill process that died while holding
// its claims: odd workers never release, and their pids are judged dead.
func claimsConcDead(pid int) bool { return pid%2 == 1 }

func claimsConcClaimer(g int) Claimer {
	return Claimer{Owner: fmt.Sprintf("w%d", g), PID: 1000 + g, Command: "run", Executable: "mill"}
}

// claimsConcOpen opens claimsConcStores stores on one temp database, as several mill
// processes would, with an injected liveness check.
func claimsConcOpen(t *testing.T) []*Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mill.db")
	var stores []*Store
	for i := 0; i < claimsConcStores; i++ {
		s, err := Open(context.Background(), path, Options{
			ClaimAlive: func(c TaskClaim) (bool, error) { return !claimsConcDead(c.PID), nil },
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { s.Close() })
		stores = append(stores, s)
	}
	for _, id := range claimsConcTasks {
		if err := stores[0].CreateTask(context.Background(), spec(id)); err != nil {
			t.Fatal(err)
		}
	}
	return stores
}

func TestConcurrentClaimsNeverHitBusyAndKeepOneOwner(t *testing.T) {
	ctx := context.Background()
	stores := claimsConcOpen(t)
	var holders [4]atomic.Int32 // live holders per task
	var claimed, busy atomic.Int32
	errs := make(chan error, claimsConcWorkers*claimsConcIterations)
	var wg sync.WaitGroup
	for g := 0; g < claimsConcWorkers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			s := stores[g%len(stores)]
			c := claimsConcClaimer(g)
			for i := 0; i < claimsConcIterations; i++ {
				ti := (g + i) % len(claimsConcTasks)
				id := claimsConcTasks[ti]
				err := s.ClaimTasks(ctx, c, []string{id})
				var be *BusyError
				switch {
				case errors.As(err, &be):
					busy.Add(1)
					continue
				case err != nil:
					errs <- fmt.Errorf("worker %d claim %s: %w", g, id, err)
					return
				}
				claimed.Add(1)
				if claimsConcDead(c.PID) {
					// Dies holding the claim: a live worker takes it over.
					continue
				}
				if !holders[ti].CompareAndSwap(0, 1) {
					errs <- fmt.Errorf("worker %d claimed %s while another live owner held it", g, id)
					return
				}
				var owner string
				if err := s.DB().QueryRowContext(ctx, `SELECT owner FROM task_claims WHERE task_id = ?`, id).Scan(&owner); err != nil {
					errs <- fmt.Errorf("worker %d read claim on %s: %w", g, id, err)
					return
				}
				if owner != c.Owner {
					errs <- fmt.Errorf("claim on %s held by %s; want %s, which just claimed it", id, owner, c.Owner)
					return
				}
				holders[ti].Store(0)
				if err := s.ReleaseClaims(ctx, c, []string{id}); err != nil {
					errs <- fmt.Errorf("worker %d release %s: %w", g, id, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if strings.Contains(err.Error(), "SQLITE_BUSY") || strings.Contains(err.Error(), "database is locked") {
			t.Errorf("SQLITE_BUSY: %v", err)
			continue
		}
		t.Error(err)
	}
	if claimed.Load() == 0 {
		t.Fatalf("no claim succeeded (%d busy)", busy.Load())
	}
	if got := claimed.Load() + busy.Load(); got != claimsConcWorkers*claimsConcIterations && !t.Failed() {
		t.Errorf("claimed %d + busy %d = %d; want every one of %d claims to succeed or be busy",
			claimed.Load(), busy.Load(), got, claimsConcWorkers*claimsConcIterations)
	}
	// Live workers released their claims; only claims of dead workers may remain.
	rows, err := stores[0].DB().QueryContext(ctx, `SELECT task_id, owner, pid FROM task_claims`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, owner string
		var pid int
		if err := rows.Scan(&id, &owner, &pid); err != nil {
			t.Fatal(err)
		}
		if !claimsConcDead(pid) {
			t.Errorf("claim on %s left held by live owner %s", id, owner)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// TestConcurrentClaimsLivenessRunsOutsideWriteTransaction checks that the liveness check
// never runs while a claim's write transaction holds the lock: from inside the check,
// another connection can still take the write lock at once.
func TestConcurrentClaimsLivenessRunsOutsideWriteTransaction(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	probe, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { probe.Close() })
	var checks atomic.Int32
	s, err := Open(ctx, path, Options{
		ClaimAlive: func(c TaskClaim) (bool, error) {
			checks.Add(1)
			// With the write lock held elsewhere this waits out busy_timeout; bound it.
			cctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
			defer cancel()
			if _, err := probe.DB().ExecContext(cctx, `UPDATE tasks SET updated_at = updated_at WHERE id = 'none'`); err != nil {
				return false, fmt.Errorf("write lock unavailable during liveness check: %w", err)
			}
			return false, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.CreateTask(ctx, spec("a")); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimTasks(ctx, claimsConcClaimer(1), []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimTasks(ctx, claimsConcClaimer(2), []string{"a"}); err != nil {
		t.Fatalf("take over dead claim: %v", err)
	}
	if _, _, err := s.RecoverInterrupted(ctx, nil); err != nil {
		t.Fatalf("RecoverInterrupted: %v", err)
	}
	if checks.Load() < 2 {
		t.Fatalf("liveness checked %d times; want at least 2", checks.Load())
	}
	got, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("ClaimedTasks = %+v; want the dead claim deleted", got)
	}
}
