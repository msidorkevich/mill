package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// AgentsFullWait returns why a queued agent command waits when running agent commands fill
// the max_parallel limit.
func AgentsFullWait(running, limit int) string {
	return slotClassFull("agents", running, limit)
}

// InFlightFullWait returns why a queued agent command waits when running tasks fill the
// max_in_flight limit.
func InFlightFullWait(running, limit int) string {
	return slotClassFull("max_in_flight", running, limit)
}

// slotClassFull returns the reason of a command whose slot class is full.
func slotClassFull(class string, used, limit int) string {
	return fmt.Sprintf("its slot class is full (%s %d of %d)", class, used, limit)
}

// SetQueuedWait records note as what the queued command id waits on ("" when nothing), and
// writes only when the note changes. A command that is not queued is left alone without an
// error, as it may just have been claimed; a claim and a requeue clear the note.
func (s *Store) SetQueuedWait(ctx context.Context, id int64, note string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE commands SET waiting = ? WHERE id = ? AND status = ? AND waiting != ? AND `+s.commandCond(""),
		s.withCommandScope(note, id, CommandQueued, note)...); err != nil {
		return fmt.Errorf("set what queued command %d waits on: %w; check that the mill database is writable and retry", id, err)
	}
	return nil
}

// QueuedCommandWaits returns, for every queued command of the store's scope, why it is not
// running yet, keyed by command id. The reasons are checked in the order ClaimCommand checks
// them: the task runs another command, a claim-taking command's task is claimed, a gate
// command's slot class is full (at least maxGates gate slots are held), and otherwise the
// executor has not taken it yet.
// For an agent command they are: its task runs another agent or gate command, the note of
// SetQueuedWait, at least maxAgents agent commands run in the store's repository, and
// otherwise the executor.
// Running commands are not in the map: their Waiting note covers a claimed command that has
// not started. It only reads.
func (s *Store) QueuedCommandWaits(ctx context.Context, maxAgents, maxGates int) (map[int64]string, error) {
	if maxAgents < 1 {
		return nil, fmt.Errorf("read why queued commands wait: the agent limit must be >= 1, got %d; pass the configured max_parallel", maxAgents)
	}
	if maxGates < 1 {
		return nil, fmt.Errorf("read why queued commands wait: the gate limit must be >= 1, got %d; pass the configured max_parallel_gates", maxGates)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("read why queued commands wait: %w; check that the mill database is readable and retry", err)
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `SELECT id, kind, task_id, waiting FROM commands WHERE status = ? AND `+s.commandCond("")+` ORDER BY id`,
		s.withCommandScope(CommandQueued)...)
	if err != nil {
		return nil, fmt.Errorf("read why queued commands wait: list the queued commands: %w; check that the mill database is readable and retry", err)
	}
	type queued struct {
		id                 int64
		kind, taskID, note string
	}
	var cmds []queued
	for rows.Next() {
		var q queued
		if err := rows.Scan(&q.id, &q.kind, &q.taskID, &q.note); err != nil {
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

	gates, agents := -1, -1 // each read once, when a command needs it
	waits := make(map[int64]string, len(cmds))
	for _, q := range cmds {
		var reason string
		var err error
		if q.kind == CommandAgent {
			reason, err = s.queuedAgentWait(ctx, tx, q.id, q.taskID, q.note, maxAgents, &agents)
		} else {
			reason, err = s.queuedCommandWait(ctx, tx, q.id, q.kind, q.taskID, maxGates, &gates)
		}
		if err != nil {
			return nil, err
		}
		waits[q.id] = reason
	}
	return waits, nil
}

// executorWait is the reason of a queued command that nothing else holds back.
const executorWait = "waiting for the executor to take it"

// queuedCommandWait returns why queued command id of kind, not an agent command, on taskID
// waits, inside the read transaction tx. gates caches the number of gate_slots rows; -1 until
// it is read.
func (s *Store) queuedCommandWait(ctx context.Context, tx *sql.Tx, id int64, kind, taskID string, maxGates int, gates *int) (string, error) {
	if taskID != "" {
		reason, err := taskRunsWait(ctx, tx, id, taskID)
		if reason != "" || err != nil {
			return reason, err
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
			return slotClassFull("gates", *gates, maxGates), nil
		}
	}
	return executorWait, nil
}

// queuedAgentWait returns why queued agent command id of taskID, with the recorded note,
// waits, inside the read transaction tx. agents caches the number of running agent commands
// of the store's repository; -1 until it is read.
func (s *Store) queuedAgentWait(ctx context.Context, tx *sql.Tx, id int64, taskID, note string, maxAgents int, agents *int) (string, error) {
	reason, err := taskRunsWait(ctx, tx, id, taskID, CommandAgent, CommandGate)
	if reason != "" || err != nil {
		return reason, err
	}
	if note != "" {
		return note, nil
	}
	if *agents < 0 {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM commands WHERE kind = ? AND status = ? AND `+s.commandCond(""),
			s.withCommandScope(CommandAgent, CommandRunning)...).Scan(agents); err != nil {
			return "", fmt.Errorf("read why command %d waits: count the running agent commands: %w; check that the mill database is readable and retry", id, err)
		}
	}
	if *agents >= maxAgents {
		return AgentsFullWait(*agents, maxAgents), nil
	}
	return executorWait, nil
}

// taskRunsWait returns the reason of queued command id when taskID runs another command of
// one of kinds (of any kind when none is given), "" when it runs none.
func taskRunsWait(ctx context.Context, tx *sql.Tx, id int64, taskID string, kinds ...string) (string, error) {
	query, args := `SELECT kind, id FROM commands WHERE task_id = ? AND status = ?`, []any{taskID, CommandRunning}
	if len(kinds) > 0 {
		query += ` AND kind IN (?` + strings.Repeat(`, ?`, len(kinds)-1) + `)`
		for _, k := range kinds {
			args = append(args, k)
		}
	}
	var runKind string
	var runID int64
	err := tx.QueryRowContext(ctx, query+` ORDER BY id LIMIT 1`, args...).Scan(&runKind, &runID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("read why command %d waits: read the running commands of %s: %w; check that the mill database is readable and retry", id, taskID, err)
	}
	return fmt.Sprintf("its task runs another command (%s %d)", runKind, runID), nil
}
