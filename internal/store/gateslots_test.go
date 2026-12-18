package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

const gateSlotPoll = time.Millisecond

// gateSlotStore opens a store at path whose liveness check reports the pids in dead as
// dead and every other pid as alive. dead may be changed while the test runs.
func gateSlotStore(t *testing.T, path string, dead *sync.Map) *Store {
	t.Helper()
	s, err := Open(context.Background(), path, Options{
		Now: func() time.Time { return fixed },
		ClaimAlive: func(c TaskClaim) (bool, error) {
			if dead == nil {
				return true, nil
			}
			_, d := dead.Load(c.PID)
			return !d, nil
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func gateSlotPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "mill.db")
}

func gateSlotHolder(n int) GateHolder {
	return GateHolder{TaskID: fmt.Sprintf("t%d", n), Attempt: 1, PID: 1000 + n}
}

func gateSlotAcquire(t *testing.T, s *Store, h GateHolder, max int, onWait func()) func() error {
	t.Helper()
	release, err := s.AcquireGateSlot(context.Background(), h, max, gateSlotPoll, onWait)
	if err != nil {
		t.Fatalf("AcquireGateSlot(%s): %v", h.TaskID, err)
	}
	return release
}

func gateSlotCount(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM gate_slots`).Scan(&n); err != nil {
		t.Fatalf("count gate slots: %v", err)
	}
	return n
}

func TestGateSlotSecondAcquirerWaitsUntilFirstReleasesWithMaxOne(t *testing.T) {
	path := gateSlotPath(t)
	s1 := gateSlotStore(t, path, nil)
	s2 := gateSlotStore(t, path, nil)
	release1 := gateSlotAcquire(t, s1, gateSlotHolder(1), 1, func() { t.Error("first acquirer waited") })

	waiting := make(chan struct{})
	type result struct {
		release func() error
		err     error
	}
	done := make(chan result, 1)
	go func() {
		r, err := s2.AcquireGateSlot(context.Background(), gateSlotHolder(2), 1, gateSlotPoll, func() { close(waiting) })
		done <- result{r, err}
	}()

	// waiting is closed before the waiter's first sleep, and done gets a value only after
	// it returns; with the slot held it cannot return, so only waiting can arrive.
	testenv.Eventually(t, "the second acquirer to wait or return", func() bool {
		select {
		case <-waiting:
			return true
		case r := <-done:
			t.Fatalf("second acquirer got a slot while the first held it (err %v)", r.err)
		default:
		}
		return false
	})
	select {
	case r := <-done:
		t.Fatalf("second acquirer returned before release (err %v)", r.err)
	default:
	}
	if err := release1(); err != nil {
		t.Fatalf("release: %v", err)
	}
	r := testenv.Receive(t, "the second acquirer's slot after the first released it", done)
	if r.err != nil {
		t.Fatalf("second AcquireGateSlot: %v", r.err)
	}
	if err := r.release(); err != nil {
		t.Fatalf("second release: %v", err)
	}
	if n := gateSlotCount(t, s1); n != 0 {
		t.Fatalf("gate slots after both released = %d, want 0", n)
	}
}

func TestGateSlotMaxTwoLetsBothAcquireWithoutWaiting(t *testing.T) {
	s := gateSlotStore(t, gateSlotPath(t), nil)
	waited := func() { t.Error("acquirer waited with a free slot") }
	r1 := gateSlotAcquire(t, s, gateSlotHolder(1), 2, waited)
	r2 := gateSlotAcquire(t, s, gateSlotHolder(2), 2, waited)
	if n := gateSlotCount(t, s); n != 2 {
		t.Fatalf("gate slots = %d, want 2", n)
	}
	for _, r := range []func() error{r1, r2} {
		if err := r(); err != nil {
			t.Fatalf("release: %v", err)
		}
	}
	if n := gateSlotCount(t, s); n != 0 {
		t.Fatalf("gate slots after release = %d, want 0", n)
	}
}

func TestGateSlotHeldByDeadPIDIsReclaimed(t *testing.T) {
	dead := &sync.Map{}
	s := gateSlotStore(t, gateSlotPath(t), dead)
	gateSlotAcquire(t, s, gateSlotHolder(1), 1, nil) // never released: its process dies
	dead.Store(gateSlotHolder(1).PID, true)

	release := gateSlotAcquire(t, s, gateSlotHolder(2), 1, func() { t.Error("waited on a slot held by a dead pid") })
	var pid int
	if err := s.DB().QueryRow(`SELECT pid FROM gate_slots`).Scan(&pid); err != nil {
		t.Fatalf("read gate slot: %v", err)
	}
	if pid != gateSlotHolder(2).PID {
		t.Fatalf("slot holder pid = %d, want %d", pid, gateSlotHolder(2).PID)
	}
	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}
}

func TestGateSlotWaitStopsWhenContextIsCancelled(t *testing.T) {
	s := gateSlotStore(t, gateSlotPath(t), nil)
	release := gateSlotAcquire(t, s, gateSlotHolder(1), 1, nil)
	defer release()

	ctx, cancel := context.WithCancel(context.Background())
	waits := 0
	done := make(chan error, 1)
	go func() {
		r, err := s.AcquireGateSlot(ctx, gateSlotHolder(2), 1, gateSlotPoll, func() { waits++; cancel() })
		if r != nil {
			err = errors.New("got a release func while the only slot was held")
		}
		done <- err
	}()
	if err := testenv.Receive(t, "AcquireGateSlot to stop after ctx was cancelled", done); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if waits != 1 {
		t.Fatalf("onWait calls = %d, want 1", waits)
	}
	if n := gateSlotCount(t, s); n != 1 {
		t.Fatalf("gate slots = %d, want 1 (only the holder's)", n)
	}
}

func TestGateSlotOnWaitCalledOnceOnlyWhenWaiting(t *testing.T) {
	// Every poll of a waiter checks the liveness of the one slot holder exactly once, so
	// the number of checks counts the waiter's completed polls.
	var checks atomic.Int32
	s, err := Open(context.Background(), gateSlotPath(t), Options{
		Now: func() time.Time { return fixed },
		ClaimAlive: func(TaskClaim) (bool, error) {
			checks.Add(1)
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	var waits atomic.Int32
	onWait := func() { waits.Add(1) }

	release1 := gateSlotAcquire(t, s, gateSlotHolder(1), 1, onWait)
	if n := waits.Load(); n != 0 {
		t.Fatalf("onWait calls without waiting = %d, want 0", n)
	}
	if n := checks.Load(); n != 0 {
		t.Fatalf("liveness checks with no slot held = %d, want 0", n)
	}

	done := make(chan error, 1)
	go func() {
		r, err := s.AcquireGateSlot(context.Background(), gateSlotHolder(2), 1, gateSlotPoll, onWait)
		if err == nil {
			err = r()
		}
		done <- err
	}()
	// Let the waiter complete many polls before freeing the slot.
	const polls = 20
	testenv.Eventually(t, fmt.Sprintf("the second acquirer to poll %d times", polls), func() bool {
		return checks.Load() >= polls
	})
	if n := waits.Load(); n != 1 {
		t.Fatalf("onWait calls after %d polls = %d, want 1", checks.Load(), n)
	}
	if err := release1(); err != nil {
		t.Fatalf("release: %v", err)
	}
	if err := testenv.Receive(t, "the second acquirer's slot", done); err != nil {
		t.Fatalf("second acquirer: %v", err)
	}
	if n := waits.Load(); n != 1 {
		t.Fatalf("onWait calls = %d, want 1", n)
	}
}

func TestGateSlotConcurrentAcquirersNeverExceedMax(t *testing.T) {
	const (
		max       = 2
		acquirers = 8
		rounds    = 5
	)
	path := gateSlotPath(t)
	stores := make([]*Store, acquirers)
	for i := range stores {
		stores[i] = gateSlotStore(t, path, nil)
	}
	var inGate, peak atomic.Int32
	var wg sync.WaitGroup
	errs := make(chan error, acquirers*rounds)
	for i := range acquirers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range rounds {
				release, err := stores[i].AcquireGateSlot(context.Background(), gateSlotHolder(i), max, gateSlotPoll, nil)
				if err != nil {
					errs <- err
					return
				}
				n := inGate.Add(1)
				for {
					p := peak.Load()
					if n <= p || peak.CompareAndSwap(p, n) {
						break
					}
				}
				time.Sleep(gateSlotPoll)
				inGate.Add(-1)
				if err := release(); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("acquirer: %v", err)
	}
	if p := peak.Load(); p > max {
		t.Fatalf("peak gates in progress = %d, want <= %d", p, max)
	}
	if n := gateSlotCount(t, stores[0]); n != 0 {
		t.Fatalf("gate slots after all released = %d, want 0", n)
	}
}

func TestGateSlotManyAcquirersOnSeparateStoresNeverHitBusy(t *testing.T) {
	const (
		max       = 2
		acquirers = 16
		rounds    = 10
		// slowCheck stands in for a slow ps call. It is spent inside the liveness
		// check and is never used to wait for state.
		slowCheck = 5 * time.Millisecond
	)
	path := gateSlotPath(t)
	stores := make([]*Store, acquirers)
	for i := range stores {
		s, err := Open(context.Background(), path, Options{
			Now: func() time.Time { return fixed },
			ClaimAlive: func(TaskClaim) (bool, error) {
				time.Sleep(slowCheck)
				return true, nil
			},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { s.Close() })
		stores[i] = s
	}
	var inGate, peak atomic.Int32
	var wg sync.WaitGroup
	errs := make(chan error, acquirers*rounds)
	for i := range acquirers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range rounds {
				release, err := stores[i].AcquireGateSlot(context.Background(), gateSlotHolder(i), max, gateSlotPoll, nil)
				if err != nil {
					errs <- err
					return
				}
				n := inGate.Add(1)
				for {
					p := peak.Load()
					if n <= p || peak.CompareAndSwap(p, n) {
						break
					}
				}
				inGate.Add(-1)
				if err := release(); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if strings.Contains(err.Error(), "SQLITE_BUSY") {
			t.Errorf("acquirer hit SQLITE_BUSY: %v", err)
			continue
		}
		t.Errorf("acquirer: %v", err)
	}
	if p := peak.Load(); p > max {
		t.Fatalf("peak gates in progress = %d, want <= %d", p, max)
	}
	if n := gateSlotCount(t, stores[0]); n != 0 {
		t.Fatalf("gate slots after all released = %d, want 0", n)
	}
}

// gateSlotCmdlineStore opens a store at path whose liveness check treats every pid as
// alive and running the command line in cmdlines (pid -> command line), judged with
// runsClaimer exactly as the real check does.
func gateSlotCmdlineStore(t *testing.T, path string, cmdlines *sync.Map) *Store {
	t.Helper()
	s, err := Open(context.Background(), path, Options{
		Now: func() time.Time { return fixed },
		ClaimAlive: func(c TaskClaim) (bool, error) {
			v, ok := cmdlines.Load(c.PID)
			if !ok {
				return false, nil
			}
			return runsClaimer(v.(string), c.Executable, c.Command), nil
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func millGateHolder(n int) GateHolder {
	h := gateSlotHolder(n)
	h.Executable = "/usr/local/bin/mill"
	h.Command = "run"
	return h
}

func TestGateSlotRecordsHolderExecutableAndCommand(t *testing.T) {
	s := gateSlotStore(t, gateSlotPath(t), nil)
	release := gateSlotAcquire(t, s, millGateHolder(1), 1, nil)
	defer release()
	var exe, cmd string
	if err := s.DB().QueryRow(`SELECT executable, command FROM gate_slots`).Scan(&exe, &cmd); err != nil {
		t.Fatalf("read gate slot: %v", err)
	}
	if exe != "/usr/local/bin/mill" || cmd != "run" {
		t.Fatalf("gate slot executable, command = %q, %q; want %q, %q", exe, cmd, "/usr/local/bin/mill", "run")
	}
}

func TestGateSlotDefaultsExecutableToThisProcess(t *testing.T) {
	s := gateSlotStore(t, gateSlotPath(t), nil)
	release := gateSlotAcquire(t, s, gateSlotHolder(1), 1, nil)
	defer release()
	var exe, cmd string
	if err := s.DB().QueryRow(`SELECT executable, command FROM gate_slots`).Scan(&exe, &cmd); err != nil {
		t.Fatalf("read gate slot: %v", err)
	}
	if exe != os.Args[0] || cmd != millSubcommand(os.Args) {
		t.Fatalf("gate slot executable, command = %q, %q; want %q, %q", exe, cmd, os.Args[0], millSubcommand(os.Args))
	}
}

func TestMillSubcommandSkipsFlags(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"mill", "run", "--parallel", "2"}, "run"},
		{[]string{"mill", "-v", "keep"}, "keep"},
		{[]string{"mill"}, ""},
		{nil, ""},
	} {
		if got := millSubcommand(tc.args); got != tc.want {
			t.Errorf("millSubcommand(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestGateSlotWithReusedPIDIsReclaimed(t *testing.T) {
	path := gateSlotPath(t)
	var cmdlines sync.Map
	h1, h2 := millGateHolder(1), millGateHolder(2)
	cmdlines.Store(h1.PID, "/usr/local/bin/mill run")
	cmdlines.Store(h2.PID, "/usr/local/bin/mill run")
	s := gateSlotCmdlineStore(t, path, &cmdlines)
	gateSlotAcquire(t, s, h1, 1, nil)

	// The holder exits and its pid is reused by an unrelated, still running program.
	cmdlines.Store(h1.PID, "/usr/bin/vim notes.txt")
	release := gateSlotAcquire(t, s, h2, 1, func() { t.Error("waited for a slot held by a reused pid") })
	defer release()
	var task string
	if err := s.DB().QueryRow(`SELECT task_id FROM gate_slots`).Scan(&task); err != nil {
		t.Fatalf("read gate slot: %v", err)
	}
	if n := gateSlotCount(t, s); n != 1 || task != h2.TaskID {
		t.Fatalf("gate slots = %d held by %q, want 1 held by %q", n, task, h2.TaskID)
	}
}

func TestGateSlotStillRunningMillIsKept(t *testing.T) {
	path := gateSlotPath(t)
	var cmdlines sync.Map
	h1, h2 := millGateHolder(1), millGateHolder(2)
	cmdlines.Store(h1.PID, "/usr/local/bin/mill run --parallel 2")
	cmdlines.Store(h2.PID, "/usr/local/bin/mill run")
	s := gateSlotCmdlineStore(t, path, &cmdlines)
	gateSlotAcquire(t, s, h1, 1, nil)

	ctx, cancel := context.WithCancel(context.Background())
	waited := false
	_, err := s.AcquireGateSlot(ctx, h2, 1, gateSlotPoll, func() { waited = true; cancel() })
	if err == nil || !errors.Is(err, context.Canceled) || !waited {
		t.Fatalf("AcquireGateSlot = %v (waited %v), want to wait until cancelled", err, waited)
	}
	var task string
	if err := s.DB().QueryRow(`SELECT task_id FROM gate_slots`).Scan(&task); err != nil {
		t.Fatalf("read gate slot: %v", err)
	}
	if task != h1.TaskID {
		t.Fatalf("gate slot held by %q, want %q", task, h1.TaskID)
	}
}

func TestGateSlotLegacyRowIsJudgedByPIDAlone(t *testing.T) {
	path := gateSlotPath(t)
	var cmdlines sync.Map
	h2 := millGateHolder(2)
	// The legacy holder's pid now runs something that is not mill run; with no recorded
	// executable or command, only the pid's liveness counts.
	cmdlines.Store(1001, "/usr/bin/vim notes.txt")
	cmdlines.Store(h2.PID, "/usr/local/bin/mill run")
	s := gateSlotCmdlineStore(t, path, &cmdlines)
	if _, err := s.DB().Exec(`INSERT INTO gate_slots (task_id, attempt, pid, acquired_at) VALUES ('legacy', 1, 1001, ?)`, s.ts()); err != nil {
		t.Fatalf("insert legacy gate slot: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	waited := false
	_, err := s.AcquireGateSlot(ctx, h2, 1, gateSlotPoll, func() { waited = true; cancel() })
	if err == nil || !errors.Is(err, context.Canceled) || !waited {
		t.Fatalf("AcquireGateSlot = %v (waited %v), want to wait while the legacy pid is alive", err, waited)
	}

	// Once the legacy pid is dead its slot is reclaimed.
	cmdlines.Delete(1001)
	release := gateSlotAcquire(t, s, h2, 1, func() { t.Error("waited for a slot held by a dead legacy pid") })
	defer release()
	if n := gateSlotCount(t, s); n != 1 {
		t.Fatalf("gate slots = %d, want 1", n)
	}
}
