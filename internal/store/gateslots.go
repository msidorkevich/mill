package store

import (
	"context"
	"fmt"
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
}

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
// alive are reclaimed. The returned release frees the slot; call it once the gate is done.
func (s *Store) AcquireGateSlot(ctx context.Context, h GateHolder, max int, poll time.Duration, onWait func()) (release func() error, err error) {
	if max < 1 {
		return nil, fmt.Errorf("acquire gate slot for %s: max_parallel_gates must be >= 1, got %d", h.TaskID, max)
	}
	if poll <= 0 {
		return nil, fmt.Errorf("acquire gate slot for %s: poll interval must be > 0, got %s", h.TaskID, poll)
	}
	h = h.withProcess()
	waited := false
	for {
		id, ok, err := s.tryGateSlot(ctx, h, max)
		if err != nil {
			return nil, fmt.Errorf("acquire gate slot for %s: %w", h.TaskID, err)
		}
		if ok {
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

// tryGateSlot reclaims slots of dead processes and takes a free slot if there is one. ok
// is false when every slot is held.
//
// The liveness check (ps) runs before the write transaction, never inside it. Open sets
// _txlock=immediate, so BeginTx takes SQLite's write lock at once. tryGateSlot used to hold
// that lock while claimsAlive ran ps. With several mill processes (or Store instances)
// polling every few milliseconds, the lock was free only for short gaps between those
// long transactions. A waiter in SQLite's busy handler sleeps with growing back-off, so it
// kept missing the gaps until busy_timeout(5000) ran out. A gate's release (a plain DELETE)
// then failed with SQLITE_BUSY. Now the write transaction holds the lock only for a few
// statements: it deletes the slots judged dead and re-counts the slots before it inserts.
// A slot inserted after the read counts as held. ids come from AUTOINCREMENT and are never
// reused, so deleting a dead slot by id cannot remove a newer slot.
func (s *Store) tryGateSlot(ctx context.Context, h GateHolder, max int) (id int64, ok bool, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, task_id, pid, executable, command FROM gate_slots ORDER BY id`)
	if err != nil {
		return 0, false, fmt.Errorf("list gate slots: %w", err)
	}
	type slot struct {
		id         int64
		taskID     string
		pid        int
		executable string
		command    string
	}
	var held []slot
	for rows.Next() {
		var sl slot
		if err := rows.Scan(&sl.id, &sl.taskID, &sl.pid, &sl.executable, &sl.command); err != nil {
			rows.Close()
			return 0, false, fmt.Errorf("list gate slots: %w", err)
		}
		held = append(held, sl)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, false, fmt.Errorf("list gate slots: %w", err)
	}
	rows.Close()

	// Rows written before migration 15 have empty executable and command and are judged
	// by pid alone.
	holders := make([]TaskClaim, len(held))
	for i, sl := range held {
		holders[i] = TaskClaim{TaskID: sl.taskID, PID: sl.pid, Executable: sl.executable, Command: sl.command}
	}
	alive, err := s.claimsAlive(holders)
	if err != nil {
		return 0, false, fmt.Errorf("check gate slots: %w", err)
	}
	var dead []slot
	inUse := 0
	for i, sl := range held {
		if alive[i] {
			inUse++
			continue
		}
		dead = append(dead, sl)
	}
	if len(dead) == 0 && inUse >= max {
		// Nothing to reclaim and nothing free: skip the write lock entirely.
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
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM gate_slots`).Scan(&n); err != nil {
		return 0, false, fmt.Errorf("count gate slots: %w", err)
	}
	if n >= max {
		// Commit anyway so reclaimed slots stay reclaimed.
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
