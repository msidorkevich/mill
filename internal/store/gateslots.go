package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"time"
)

// GateHolder identifies who holds a gate slot: the task attempt running its gate and the
// mill process running it. Executable and Command identify that process the way a
// Claimer does, so a slot whose pid was reused by another program is reclaimed; when
// empty they default to this process (argv[0] and its mill subcommand).
type GateHolder struct {
	TaskID     string
	Attempt    int
	PID        int
	Executable string // argv[0] of the holding process
	Command    string // mill subcommand of the holding process, e.g. "run"
	// Priority orders holders waiting for a slot: a freed slot goes to the highest
	// Priority, then to the holder that started waiting first.
	Priority int
}

// KeeperGatePriority is the GateHolder.Priority of keeper gate work: the combined check's
// probe and the gate of publish, keeper, sync and rebase. It is above every task-gate
// priority (the pipeline's gatePriority returns dependent-chain lengths, far below it), so a
// freed slot goes to a waiting keeper gate before a new task's gate.
const KeeperGatePriority = 1 << 30

// withProcess fills the holder's empty Executable and Command from this process.
func (h GateHolder) withProcess() GateHolder {
	if h.Executable == "" && len(os.Args) > 0 {
		h.Executable = os.Args[0]
	}
	if h.Command == "" {
		h.Command = millSubcommand(os.Args)
	}
	return h
}

// millSubcommand returns the first argument after argv[0] that is not a flag, or "" when
// there is none.
func millSubcommand(args []string) string {
	if len(args) < 2 {
		return ""
	}
	for _, a := range args[1:] {
		if a != "" && !strings.HasPrefix(a, "-") {
			return a
		}
	}
	return ""
}

// AcquireGateSlot takes one of max gate slots shared by every mill process on this
// database. When all slots are held it calls onWait once (if not nil) and polls every
// poll until a slot frees up or ctx is done. Slots held by a process that is no longer
// alive are reclaimed. While it waits, the holder is queued in gate_slot_waiters: a freed
// slot goes to the live waiter with the highest Priority, and among equal priorities to the
// one that started waiting first. The queue row is removed when AcquireGateSlot returns.
// The returned release frees the slot; call it once the gate is done.
func (s *Store) AcquireGateSlot(ctx context.Context, h GateHolder, max int, poll time.Duration, onWait func()) (release func() error, err error) {
	if max < 1 {
		return nil, fmt.Errorf("acquire gate slot for %s: max_parallel_gates must be >= 1, got %d", h.TaskID, max)
	}
	if poll <= 0 {
		return nil, fmt.Errorf("acquire gate slot for %s: poll interval must be > 0, got %s", h.TaskID, poll)
	}
	h = h.withProcess()
	res, err := s.db.ExecContext(ctx, `INSERT INTO gate_slot_waiters (task_id, attempt, pid, executable, command, priority) VALUES (?, ?, ?, ?, ?, ?)`,
		h.TaskID, h.Attempt, h.PID, h.Executable, h.Command, h.Priority)
	if err != nil {
		return nil, fmt.Errorf("acquire gate slot for %s: queue as a waiter: %w", h.TaskID, err)
	}
	waiter, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("acquire gate slot for %s: queue as a waiter: %w", h.TaskID, err)
	}
	// The slot's insert deletes the waiter row in the same transaction; on every other
	// return the row is deleted here, even after ctx ended.
	acquired := false
	defer func() {
		if acquired {
			return
		}
		if _, derr := s.db.ExecContext(context.WithoutCancel(ctx), `DELETE FROM gate_slot_waiters WHERE id = ?`, waiter); derr != nil {
			err = errors.Join(err, fmt.Errorf("leave the gate slot queue for %s: %w; the row is reclaimed once pid %d exits", h.TaskID, derr, h.PID))
		}
	}()
	waited := false
	for {
		id, ok, err := s.tryGateSlot(ctx, h, max, waiter, false)
		if err != nil {
			return nil, fmt.Errorf("acquire gate slot for %s: %w", h.TaskID, err)
		}
		if ok {
			acquired = true
			return s.gateSlotRelease(ctx, h, id), nil
		}
		if !waited {
			waited = true
			if onWait != nil {
				onWait()
			}
		}
		t := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, fmt.Errorf("acquire gate slot for %s: stopped waiting for a free slot (%d in use): %w", h.TaskID, max, ctx.Err())
		case <-t.C:
		}
	}
}

// noWaiter is the waiter id tryGateSlot gets for a holder with no row in
// gate_slot_waiters. It is larger than every AUTOINCREMENT id, so every queued waiter of
// equal priority started waiting earlier and ranks ahead.
const noWaiter = math.MaxInt64

// TryGateSlot takes one of max gate slots shared by every mill process on this database,
// the slots AcquireGateSlot takes, without waiting. ok is false when every slot is held by a
// live holder or when a live holder queued in AcquireGateSlot ranks ahead of h (higher
// Priority, or equal Priority, since it started waiting earlier). TryGateSlot never queues h
// as a waiter. Slots and waiters of processes that are no longer alive are reclaimed. The
// returned release frees the slot; a second call frees nothing.
func (s *Store) TryGateSlot(ctx context.Context, h GateHolder, max int) (release func() error, ok bool, err error) {
	if max < 1 {
		return nil, false, fmt.Errorf("try gate slot for %s: max_parallel_gates must be >= 1, got %d", h.TaskID, max)
	}
	h = h.withProcess()
	id, ok, err := s.tryGateSlot(ctx, h, max, noWaiter, true)
	if err != nil {
		return nil, false, fmt.Errorf("try gate slot for %s: %w", h.TaskID, err)
	}
	if !ok {
		return nil, false, nil
	}
	return s.gateSlotRelease(ctx, h, id), true, nil
}

// gateHolderRow is a row of gate_slots or gate_slot_waiters as tryGateSlot reads it.
type gateHolderRow struct {
	id         int64
	taskID     string
	pid        int
	executable string
	command    string
	priority   int
}

// listGateHolderRows reads the holder rows of query, which selects id, task_id, pid,
// executable, command and priority.
func (s *Store) listGateHolderRows(ctx context.Context, query string) ([]gateHolderRow, error) {
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []gateHolderRow
	for rows.Next() {
		var r gateHolderRow
		if err := rows.Scan(&r.id, &r.taskID, &r.pid, &r.executable, &r.command, &r.priority); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// tryGateSlot reclaims slots and queued waiters of dead processes and takes a free slot
// for waiter (h's row in gate_slot_waiters) if one is free for it. ok is false when every
// slot is held, or when the live waiters ranked ahead of waiter (higher priority, or equal
// priority and a smaller id) are at least as many as the free slots. Taking the slot
// deletes waiter's row in the same transaction. With strict, a single live waiter ranked
// ahead is enough to make ok false, even when more slots are free: TryGateSlot passes it,
// with waiter noWaiter, so a holder that never queued does not take a slot ahead of one
// that did.
//
// The liveness check (ps) runs before the write transaction, never inside it. Open sets
// _txlock=immediate, so BeginTx takes SQLite's write lock at once. tryGateSlot used to hold
// that lock while claimsAlive ran ps. With several mill processes (or Store instances)
// polling every few milliseconds, the lock was free only for short gaps between those
// long transactions. A waiter in SQLite's busy handler sleeps with growing back-off, so it
// kept missing the gaps until busy_timeout(5000) ran out. A gate's release (a plain DELETE)
// then failed with SQLITE_BUSY. Now the write transaction holds the lock only for a few
// statements: it deletes the slots and waiters judged dead, re-counts the slots and the
// waiters ahead before it inserts. A slot or waiter inserted after the read counts as live.
// ids come from AUTOINCREMENT and are never reused, so deleting a dead row by id cannot
// remove a newer one.
func (s *Store) tryGateSlot(ctx context.Context, h GateHolder, max int, waiter int64, strict bool) (id int64, ok bool, err error) {
	// blocked reports whether ahead waiters ranked ahead leave no slot for h when inUse
	// slots are held.
	blocked := func(inUse, ahead int) bool {
		if inUse >= max {
			return true
		}
		if strict {
			return ahead > 0
		}
		return ahead >= max-inUse
	}
	held, err := s.listGateHolderRows(ctx, `SELECT id, task_id, pid, executable, command, 0 FROM gate_slots ORDER BY id`)
	if err != nil {
		return 0, false, fmt.Errorf("list gate slots: %w", err)
	}
	queued, err := s.listGateHolderRows(ctx, `SELECT id, task_id, pid, executable, command, priority FROM gate_slot_waiters ORDER BY id`)
	if err != nil {
		return 0, false, fmt.Errorf("list gate slot waiters: %w", err)
	}
	var waiters []gateHolderRow
	for _, w := range queued {
		if w.id != waiter {
			waiters = append(waiters, w)
		}
	}

	// Rows written before migration 15 have empty executable and command and are judged
	// by pid alone.
	holders := make([]TaskClaim, 0, len(held)+len(waiters))
	for _, r := range append(append([]gateHolderRow(nil), held...), waiters...) {
		holders = append(holders, TaskClaim{TaskID: r.taskID, PID: r.pid, Executable: r.executable, Command: r.command})
	}
	alive, err := s.claimsAlive(holders)
	if err != nil {
		return 0, false, fmt.Errorf("check gate slots: %w", err)
	}
	var dead, deadWaiters []gateHolderRow
	inUse := 0
	for i, sl := range held {
		if alive[i] {
			inUse++
			continue
		}
		dead = append(dead, sl)
	}
	ahead := 0
	for i, w := range waiters {
		if !alive[len(held)+i] {
			deadWaiters = append(deadWaiters, w)
			continue
		}
		if w.priority > h.Priority || (w.priority == h.Priority && w.id < waiter) {
			ahead++
		}
	}
	if len(dead) == 0 && len(deadWaiters) == 0 && blocked(inUse, ahead) {
		// Nothing to reclaim and no slot free for this waiter: skip the write lock entirely.
		return 0, false, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	for _, sl := range dead {
		if _, err := tx.ExecContext(ctx, `DELETE FROM gate_slots WHERE id = ?`, sl.id); err != nil {
			return 0, false, fmt.Errorf("reclaim gate slot of dead or reused pid %d on %s: %w", sl.pid, sl.taskID, err)
		}
	}
	for _, w := range deadWaiters {
		if _, err := tx.ExecContext(ctx, `DELETE FROM gate_slot_waiters WHERE id = ?`, w.id); err != nil {
			return 0, false, fmt.Errorf("reclaim gate slot waiter of dead or reused pid %d on %s: %w", w.pid, w.taskID, err)
		}
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM gate_slots`).Scan(&n); err != nil {
		return 0, false, fmt.Errorf("count gate slots: %w", err)
	}
	if n < max {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM gate_slot_waiters WHERE id <> ? AND (priority > ? OR (priority = ? AND id < ?))`,
			waiter, h.Priority, h.Priority, waiter).Scan(&ahead); err != nil {
			return 0, false, fmt.Errorf("count gate slot waiters ahead of %s: %w", h.TaskID, err)
		}
	}
	if n >= max || blocked(n, ahead) {
		// Commit anyway so reclaimed slots and waiters stay reclaimed.
		if err := tx.Commit(); err != nil {
			return 0, false, fmt.Errorf("commit gate slot reclaim: %w", err)
		}
		return 0, false, nil
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO gate_slots (task_id, attempt, pid, executable, command, acquired_at) VALUES (?, ?, ?, ?, ?, ?)`,
		h.TaskID, h.Attempt, h.PID, h.Executable, h.Command, s.ts())
	if err != nil {
		return 0, false, fmt.Errorf("insert gate slot: %w", err)
	}
	id, err = res.LastInsertId()
	if err != nil {
		return 0, false, fmt.Errorf("insert gate slot: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gate_slot_waiters WHERE id = ?`, waiter); err != nil {
		return 0, false, fmt.Errorf("leave the gate slot queue: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, false, fmt.Errorf("commit gate slot: %w", err)
	}
	return id, true, nil
}

// gateSlotRelease returns the release func for slot id. It runs even after ctx is
// cancelled, so a gate interrupted by cancellation still frees its slot.
func (s *Store) gateSlotRelease(ctx context.Context, h GateHolder, id int64) func() error {
	ctx = context.WithoutCancel(ctx)
	return func() error {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM gate_slots WHERE id = ?`, id); err != nil {
			return fmt.Errorf("release gate slot of %s attempt %d: %w; it is reclaimed once pid %d exits", h.TaskID, h.Attempt, err, h.PID)
		}
		return nil
	}
}
