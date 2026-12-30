package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Kinds of keeper work.
const (
	CommandCIFix      = "ci-fix"     // fix the failing CI of a task's pull request
	CommandKeeperGate = "gate"       // run the gate of a task
	CommandRetryHeld  = "retry-held" // re-prepare a task that keeps its approval
)

// States of keeper work.
const (
	CommandQueued  = "queued"
	CommandRunning = "running"
	CommandDone    = "done"
	CommandFailed  = "failed"
)

// Command is an item of the keeper work queue: work the keeper asks for on a task, run
// later by a worker. ClaimedAt, StartedAt and EndedAt are zero until the item is claimed,
// starts and ends; an item claimed but not started has ClaimedAt set and StartedAt zero.
// Waiting says what a claimed item waits on before it starts, "" when nothing.
type Command struct {
	ID        int64
	Kind      string
	TaskID    string
	Reason    string
	State     string
	Holder    string
	QueuedAt  time.Time
	ClaimedAt time.Time
	StartedAt time.Time
	EndedAt   time.Time
	Outcome   string
	Waiting   string
}

const keeperWorkCols = `id, kind, task_id, reason, state, owner, queued_at, claimed_at, started_at, ended_at, outcome, waiting`

// QueueCommand queues work of kind on task taskID for reason at at and returns its id. When
// an item of the same kind for the task is already queued or running, it adds none and returns
// the id of that item with queued false.
func (s *Store) QueueCommand(ctx context.Context, kind, taskID, reason string, at time.Time) (id int64, queued bool, err error) {
	if kind != CommandCIFix && kind != CommandKeeperGate && kind != CommandRetryHeld {
		return 0, false, fmt.Errorf("queue keeper work on %s: unknown kind %q; use %q, %q or %q", taskID, kind, CommandCIFix, CommandKeeperGate, CommandRetryHeld)
	}
	if taskID == "" {
		return 0, false, fmt.Errorf("queue %s keeper work: the task id is empty; pass the task the work is for", kind)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, fmt.Errorf("queue %s keeper work on %s: %w; check that the mill database is writable and retry", kind, taskID, err)
	}
	defer tx.Rollback()
	// The unique index keeper_work_active keeps a second queued or running item out.
	res, err := tx.ExecContext(ctx, `INSERT INTO keeper_work (kind, task_id, reason, state, queued_at)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`, kind, taskID, reason, CommandQueued, at.UTC().Format(timeLayout))
	if err != nil {
		return 0, false, fmt.Errorf("queue %s keeper work on %s: %w; check that the task exists and the mill database is writable, then retry", kind, taskID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, false, fmt.Errorf("queue %s keeper work on %s: %w", kind, taskID, err)
	}
	if n == 1 {
		id, err = res.LastInsertId()
		if err != nil {
			return 0, false, fmt.Errorf("queue %s keeper work on %s: %w", kind, taskID, err)
		}
		queued = true
	} else if err := tx.QueryRowContext(ctx, `SELECT id FROM keeper_work
		WHERE kind = ? AND task_id = ? AND state IN (?, ?)`, kind, taskID, CommandQueued, CommandRunning).Scan(&id); err != nil {
		return 0, false, fmt.Errorf("queue %s keeper work on %s: read the item already queued: %w; check that the mill database is readable and retry", kind, taskID, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, false, fmt.Errorf("queue %s keeper work on %s: %w; check that the mill database is writable and retry", kind, taskID, err)
	}
	return id, queued, nil
}

// CommandQueue returns the queued and running keeper work of the store's repository,
// oldest first.
func (s *Store) CommandQueue(ctx context.Context) ([]Command, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+keeperWorkCols+` FROM keeper_work
		WHERE state IN (?, ?) AND `+s.repoTaskCond("task_id")+` ORDER BY queued_at, id`,
		s.withRepo(CommandQueued, CommandRunning)...)
	if err != nil {
		return nil, fmt.Errorf("list keeper work: %w; check that the mill database is readable and retry", err)
	}
	defer rows.Close()
	var out []Command
	for rows.Next() {
		w, err := scanCommand(rows)
		if err != nil {
			return nil, fmt.Errorf("list keeper work: %w", err)
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list keeper work: %w; check that the mill database is readable and retry", err)
	}
	return out, nil
}

// LatestEndedCommand returns the keeper work of kind on task taskID that was queued last
// among the items that ended (done or failed); ok is false when none ended. It changes nothing.
func (s *Store) LatestEndedCommand(ctx context.Context, kind, taskID string) (w Command, ok bool, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+keeperWorkCols+` FROM keeper_work
		WHERE kind = ? AND task_id = ? AND state IN (?, ?) AND `+s.repoTaskCond("task_id")+` ORDER BY id DESC LIMIT 1`,
		s.withRepo(kind, taskID, CommandDone, CommandFailed)...)
	if err != nil {
		return Command{}, false, fmt.Errorf("read the ended %s keeper work of %s: %w; check that the mill database is readable and retry", kind, taskID, err)
	}
	defer rows.Close()
	if rows.Next() {
		if w, err = scanCommand(rows); err != nil {
			return Command{}, false, fmt.Errorf("read the ended %s keeper work of %s: %w", kind, taskID, err)
		}
		ok = true
	}
	if err := rows.Err(); err != nil {
		return Command{}, false, fmt.Errorf("read the ended %s keeper work of %s: %w; check that the mill database is readable and retry", kind, taskID, err)
	}
	return w, ok, nil
}

// FinishCommand records that the running keeper work id ended at at in state (done or
// failed) with outcome, and releases the claim its owner holds on its task. An unknown item,
// one of another repository or one not running is an error.
func (s *Store) FinishCommand(ctx context.Context, id int64, state, outcome string, at time.Time) error {
	if state != CommandDone && state != CommandFailed {
		return fmt.Errorf("finish keeper work %d: state %q is not %q or %q; pass one of them", id, state, CommandDone, CommandFailed)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("finish keeper work %d: %w; check that the mill database is writable and retry", id, err)
	}
	defer tx.Rollback()
	var cur, kind, taskID, owner string
	err = tx.QueryRowContext(ctx, `SELECT state, kind, task_id, owner FROM keeper_work WHERE id = ? AND `+s.repoTaskCond("task_id"),
		s.withRepo(id)...).Scan(&cur, &kind, &taskID, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("finish keeper work %d: no such keeper work in this repository; list the queue and pass the id of a running item", id)
	}
	if err != nil {
		return fmt.Errorf("finish keeper work %d: %w; check that the mill database is readable and retry", id, err)
	}
	if cur != CommandRunning {
		return fmt.Errorf("finish keeper work %d (%s on %s): it is %s, not running; only a running item can be finished", id, kind, taskID, cur)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE keeper_work SET state = ?, outcome = ?, ended_at = ? WHERE id = ?`,
		state, outcome, at.UTC().Format(timeLayout), id); err != nil {
		return fmt.Errorf("finish keeper work %d: %w; check that the mill database is writable and retry", id, err)
	}
	if owner != "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_claims WHERE task_id = ? AND owner = ?`, taskID, owner); err != nil {
			return fmt.Errorf("finish keeper work %d: release the claim on %s: %w; check that the mill database is writable and retry", id, taskID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("finish keeper work %d: %w; check that the mill database is writable and retry", id, err)
	}
	return nil
}

// RequeueCommand gives the running keeper work id back to the queue unstarted: it is queued
// again with no owner, claim or start time and no waiting note, and the claim its owner holds on its task is released, so
// the next claim takes it up. An unknown item, one of another repository or one not running is
// an error.
func (s *Store) RequeueCommand(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("requeue keeper work %d: %w; check that the mill database is writable and retry", id, err)
	}
	defer tx.Rollback()
	var cur, kind, taskID, owner string
	err = tx.QueryRowContext(ctx, `SELECT state, kind, task_id, owner FROM keeper_work WHERE id = ? AND `+s.repoTaskCond("task_id"),
		s.withRepo(id)...).Scan(&cur, &kind, &taskID, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("requeue keeper work %d: no such keeper work in this repository; list the queue and pass the id of a running item", id)
	}
	if err != nil {
		return fmt.Errorf("requeue keeper work %d: %w; check that the mill database is readable and retry", id, err)
	}
	if cur != CommandRunning {
		return fmt.Errorf("requeue keeper work %d (%s on %s): it is %s, not running; only a running item can be requeued", id, kind, taskID, cur)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE keeper_work SET state = ?, owner = '', claimed_at = NULL, started_at = NULL, waiting = '' WHERE id = ?`,
		CommandQueued, id); err != nil {
		return fmt.Errorf("requeue keeper work %d: %w; check that the mill database is writable and retry", id, err)
	}
	if owner != "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_claims WHERE task_id = ? AND owner = ?`, taskID, owner); err != nil {
			return fmt.Errorf("requeue keeper work %d: release the claim on %s: %w; check that the mill database is writable and retry", id, taskID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("requeue keeper work %d: %w; check that the mill database is writable and retry", id, err)
	}
	return nil
}

// StartCommand records that the keeper work id, running for owner, started its work at at,
// and clears what it waited on. An unknown item, one of another repository, or one not running
// for owner is an error.
func (s *Store) StartCommand(ctx context.Context, id int64, owner string, at time.Time) error {
	return s.updateOwnedCommand(ctx, "start", id, owner, `started_at = ?, waiting = ''`, at.UTC().Format(timeLayout))
}

// SetCommandWaiting records note as what the keeper work id, running for owner but not yet
// started, waits on ("" when nothing). An unknown item, one of another repository, or one not
// running for owner is an error.
func (s *Store) SetCommandWaiting(ctx context.Context, id int64, owner, note string) error {
	return s.updateOwnedCommand(ctx, "set the waiting note of", id, owner, `waiting = ?`, note)
}

// updateOwnedCommand sets set (with its argument arg) on the keeper work id when it is
// running for owner; verb names the action in errors.
func (s *Store) updateOwnedCommand(ctx context.Context, verb string, id int64, owner, set string, arg any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s keeper work %d: %w; check that the mill database is writable and retry", verb, id, err)
	}
	defer tx.Rollback()
	var cur, kind, taskID, curOwner string
	err = tx.QueryRowContext(ctx, `SELECT state, kind, task_id, owner FROM keeper_work WHERE id = ? AND `+s.repoTaskCond("task_id"),
		s.withRepo(id)...).Scan(&cur, &kind, &taskID, &curOwner)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%s keeper work %d: no such keeper work in this repository; list the queue and pass the id of a running item", verb, id)
	}
	if err != nil {
		return fmt.Errorf("%s keeper work %d: %w; check that the mill database is readable and retry", verb, id, err)
	}
	if cur != CommandRunning || curOwner != owner {
		return fmt.Errorf("%s keeper work %d (%s on %s): it is %s for owner %q, not running for %q; claim the item before acting on it", verb, id, kind, taskID, cur, curOwner, owner)
	}
	// set is a constant of the callers above; only arg is a value.
	if _, err := tx.ExecContext(ctx, `UPDATE keeper_work SET `+set+` WHERE id = ?`, arg, id); err != nil {
		return fmt.Errorf("%s keeper work %d: %w; check that the mill database is writable and retry", verb, id, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s keeper work %d: %w; check that the mill database is writable and retry", verb, id, err)
	}
	return nil
}

// scanCommand reads a row of keeperWorkCols.
func scanCommand(rows *sql.Rows) (Command, error) {
	var w Command
	var queuedAt string
	var claimedAt, startedAt, endedAt sql.NullString
	if err := rows.Scan(&w.ID, &w.Kind, &w.TaskID, &w.Reason, &w.State, &w.Holder, &queuedAt, &claimedAt, &startedAt, &endedAt, &w.Outcome, &w.Waiting); err != nil {
		return Command{}, err
	}
	var err error
	if w.QueuedAt, err = rowTime("keeper_work", w.ID, "queued_at", queuedAt); err != nil {
		return Command{}, err
	}
	if claimedAt.Valid && claimedAt.String != "" {
		if w.ClaimedAt, err = rowTime("keeper_work", w.ID, "claimed_at", claimedAt.String); err != nil {
			return Command{}, err
		}
	}
	if startedAt.Valid && startedAt.String != "" {
		if w.StartedAt, err = rowTime("keeper_work", w.ID, "started_at", startedAt.String); err != nil {
			return Command{}, err
		}
	}
	if endedAt.Valid && endedAt.String != "" {
		if w.EndedAt, err = rowTime("keeper_work", w.ID, "ended_at", endedAt.String); err != nil {
			return Command{}, err
		}
	}
	return w, nil
}
