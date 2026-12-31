package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// QueuedCommandWaits returns, for every queued command of the store's scope, why it is not
// running yet, keyed by command id. The reasons are checked in the order ClaimCommand checks
// them: the task runs another command, a keeper gate's parent has a command queued or
// running, a claim-taking command's task is claimed, a gate command's slot class is full
// (at least maxGates gate slots are held), and otherwise the executor has not taken it yet.
// Running commands are not in the map: their Waiting note covers a claimed command that has
// not started. It only reads.
func (s *Store) QueuedCommandWaits(ctx context.Context, maxGates int) (map[int64]string, error) {
	if maxGates < 1 {
		return nil, fmt.Errorf("read why queued commands wait: the gate limit must be >= 1, got %d; pass the configured max_parallel_gates", maxGates)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("read why queued commands wait: %w; check that the mill database is readable and retry", err)
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `SELECT id, kind, task_id FROM commands WHERE status = ? AND `+s.commandCond("")+` ORDER BY id`,
		s.withCommandScope(CommandQueued)...)
	if err != nil {
		return nil, fmt.Errorf("read why queued commands wait: list the queued commands: %w; check that the mill database is readable and retry", err)
	}
	type queued struct {
		id           int64
		kind, taskID string
	}
	var cmds []queued
	for rows.Next() {
		var q queued
		if err := rows.Scan(&q.id, &q.kind, &q.taskID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read why queued commands wait: read the queued commands: %w; check that the mill database is readable and retry", err)
		}
		cmds = append(cmds, q)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("read why queued commands wait: read the queued commands: %w; check that the mill database is readable and retry", err)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read why queued commands wait: read the queued commands: %w; check that the mill database is readable and retry", err)
	}

	gates := -1 // read once, when a gate command needs it
	waits := make(map[int64]string, len(cmds))
	for _, q := range cmds {
		reason, err := s.queuedCommandWait(ctx, tx, q.id, q.kind, q.taskID, maxGates, &gates)
		if err != nil {
			return nil, err
		}
		waits[q.id] = reason
	}
	return waits, nil
}

// queuedCommandWait returns why queued command id of kind on taskID waits, inside the read
// transaction tx. gates caches the number of gate_slots rows; -1 until it is read.
func (s *Store) queuedCommandWait(ctx context.Context, tx *sql.Tx, id int64, kind, taskID string, maxGates int, gates *int) (string, error) {
	if taskID != "" {
		var runKind string
		var runID int64
		err := tx.QueryRowContext(ctx, `SELECT kind, id FROM commands WHERE task_id = ? AND status = ? ORDER BY id LIMIT 1`,
			taskID, CommandRunning).Scan(&runKind, &runID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return "", fmt.Errorf("read why command %d waits: read the running commands of %s: %w; check that the mill database is readable and retry", id, taskID, err)
		default:
			return fmt.Sprintf("its task runs another command (%s %d)", runKind, runID), nil
		}
	}
	if kind == CommandKeeperGate {
		var parent, pKind, pState string
		err := tx.QueryRowContext(ctx, `SELECT w.task_id, w.kind, w.status FROM commands w JOIN deps d ON d.depends_on = w.task_id
			WHERE d.task_id = ? AND w.status IN (?, ?) ORDER BY w.task_id, w.id LIMIT 1`,
			taskID, CommandQueued, CommandRunning).Scan(&parent, &pKind, &pState)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return "", fmt.Errorf("read why command %d waits: read the commands of the parents of %s: %w; check that the mill database is readable and retry", id, taskID, err)
		default:
			return fmt.Sprintf("its input is not ready: %s has a %s command %s", parent, pKind, pState), nil
		}
	}
	if takesTaskClaim(kind, taskID) {
		var command string
		var pid int
		err := tx.QueryRowContext(ctx, `SELECT command, pid FROM task_claims WHERE task_id = ?`, taskID).Scan(&command, &pid)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return "", fmt.Errorf("read why command %d waits: read the claim on %s: %w; check that the mill database is readable and retry", id, taskID, err)
		default:
			return fmt.Sprintf("its task is claimed by %s (pid %d)", command, pid), nil
		}
	}
	if kind == CommandGate {
		if *gates < 0 {
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM gate_slots`).Scan(gates); err != nil {
				return "", fmt.Errorf("read why command %d waits: count the gate slots: %w; check that the mill database is readable and retry", id, err)
			}
		}
		if *gates >= maxGates {
			return fmt.Sprintf("its slot class is full (gates %d of %d)", *gates, maxGates), nil
		}
	}
	return "waiting for the executor to take it", nil
}
