package store

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

func gateSlotWaiterCount(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM gate_slot_waiters`).Scan(&n); err != nil {
		t.Fatalf("count gate slot waiters: %v", err)
	}
	return n
}

func gateSlotHolders(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.DB().Query(`SELECT task_id FROM gate_slots ORDER BY id`)
	if err != nil {
		t.Fatalf("list gate slots: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan gate slot: %v", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("list gate slots: %v", err)
	}
	return out
}

func TestKeeperGateTakesFreedSlotBeforeTaskGate(t *testing.T) {
	path := gateSlotPath(t)
	s := gateSlotStore(t, path, nil)
	const max = 1
	release := gateSlotAcquire(t, s, gateSlotHolder(1), max, nil)

	type result struct {
		release func() error
		err     error
	}
	acquire := func(h GateHolder) (<-chan result, chan struct{}) {
		done := make(chan result, 1)
		end := make(chan struct{})
		go func() {
			defer close(end)
			r, err := s.AcquireGateSlot(context.Background(), h, max, gateSlotPoll, nil)
			done <- result{r, err}
		}()
		return done, end
	}

	// The task gate has a long dependent chain and queues first.
	task := gateSlotHolder(2)
	task.Priority = 1000
	taskDone, taskEnd := acquire(task)
	testenv.EventuallyUntil(t, "the task gate to queue as a waiter", func() bool {
		return gateSlotWaiterCount(t, s) == 1
	}, testenv.End{What: "the task gate's AcquireGateSlot returned", C: taskEnd})

	keeper := GateHolder{TaskID: "keeper", Attempt: 1, PID: 2000, Priority: KeeperGatePriority}
	keeperDone, keeperEnd := acquire(keeper)
	testenv.EventuallyUntil(t, "the keeper gate to queue as a second waiter", func() bool {
		return gateSlotWaiterCount(t, s) == 2
	}, testenv.End{What: "the keeper gate's AcquireGateSlot returned", C: keeperEnd})

	if err := release(); err != nil {
		t.Fatalf("release the first slot: %v", err)
	}

	k := testenv.Receive(t, "the keeper gate's slot after the first release", keeperDone)
	if k.err != nil {
		t.Fatalf("keeper AcquireGateSlot: %v", k.err)
	}
	// The keeper holds the only slot, so the task gate cannot have it yet.
	select {
	case r := <-taskDone:
		t.Fatalf("task gate got a slot while the keeper gate held it (err %v)", r.err)
	default:
	}
	if got := gateSlotHolders(t, s); len(got) != 1 || got[0] != "keeper" {
		t.Fatalf("gate slot holders after the release = %v, want [keeper]", got)
	}
	if n := gateSlotWaiterCount(t, s); n != 1 {
		t.Fatalf("gate slot waiters while the keeper holds the slot = %d, want 1 (the task gate)", n)
	}

	if err := k.release(); err != nil {
		t.Fatalf("release the keeper slot: %v", err)
	}
	r := testenv.Receive(t, "the task gate's slot after the keeper released it", taskDone)
	if r.err != nil {
		t.Fatalf("task AcquireGateSlot: %v", r.err)
	}
	if got := gateSlotHolders(t, s); len(got) != 1 || got[0] != task.TaskID {
		t.Fatalf("gate slot holders after the keeper released = %v, want [%s]", got, task.TaskID)
	}
	if err := r.release(); err != nil {
		t.Fatalf("release the task slot: %v", err)
	}
}
