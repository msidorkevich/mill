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
	KeeperWorkCIFix     = "ci-fix"     // fix the failing CI of a task's pull request
	KeeperWorkGate      = "gate"       // run the gate of a task
	KeeperWorkRetryHeld = "retry-held" // re-prepare a task that keeps its approval
)

// States of keeper work.
const (
	KeeperWorkQueued  = "queued"
	KeeperWorkRunning = "running"
	KeeperWorkDone    = "done"
	KeeperWorkFailed  = "failed"
)

// KeeperWork is an item of the keeper work queue: work the keeper asks for on a task, run
// later by a worker. StartedAt and EndedAt are zero until the item starts and ends.
type KeeperWork struct {
	ID        int64
	Kind      string
	TaskID    string
	Reason    string
	State     string
	Owner     string
	QueuedAt  time.Time
	StartedAt time.Time
	EndedAt   time.Time
	Outcome   string
}

const keeperWorkCols = `id, kind, task_id, reason, state, owner, queued_at, started_at, ended_at, outcome`

// QueueKeeperWork queues work of kind on task taskID for reason at at and returns its id. When
// an item of the same kind for the task is already queued or running, it adds none and returns
// the id of that item with queued false.
func (s *Store) QueueKeeperWork(ctx context.Context, kind, taskID, reason string, at time.Time) (id int64, queued bool, err error) {
	if kind != KeeperWorkCIFix && kind != KeeperWorkGate && kind != KeeperWorkRetryHeld {
		return 0, false, fmt.Errorf("queue keeper work on %s: unknown kind %q; use %q, %q or %q", taskID, kind, KeeperWorkCIFix, KeeperWorkGate, KeeperWorkRetryHeld)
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
		VALUES (?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`, kind, taskID, reason, KeeperWorkQueued, at.UTC().Format(timeLayout))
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
		WHERE kind = ? AND task_id = ? AND state IN (?, ?)`, kind, taskID, KeeperWorkQueued, KeeperWorkRunning).Scan(&id); err != nil {
		return 0, false, fmt.Errorf("queue %s keeper work on %s: read the item already queued: %w; check that the mill database is readable and retry", kind, taskID, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, false, fmt.Errorf("queue %s keeper work on %s: %w; check that the mill database is writable and retry", kind, taskID, err)
	}
	return id, queued, nil
}

// KeeperWorkQueue returns the queued and running keeper work of the store's repository,
// oldest first.
func (s *Store) KeeperWorkQueue(ctx context.Context) ([]KeeperWork, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+keeperWorkCols+` FROM keeper_work
		WHERE state IN (?, ?) AND `+s.repoTaskCond("task_id")+` ORDER BY queued_at, id`,
		s.withRepo(KeeperWorkQueued, KeeperWorkRunning)...)
	if err != nil {
		return nil, fmt.Errorf("list keeper work: %w; check that the mill database is readable and retry", err)
	}
	defer rows.Close()
	var out []KeeperWork
	for rows.Next() {
		w, err := scanKeeperWork(rows)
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

// FinishKeeperWork records that the running keeper work id ended at at in state (done or
// failed) with outcome, and releases the claim its owner holds on its task. An unknown item,
// one of another repository or one not running is an error.
func (s *Store) FinishKeeperWork(ctx context.Context, id int64, state, outcome string, at time.Time) error {
	if state != KeeperWorkDone && state != KeeperWorkFailed {
		return fmt.Errorf("finish keeper work %d: state %q is not %q or %q; pass one of them", id, state, KeeperWorkDone, KeeperWorkFailed)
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
	if cur != KeeperWorkRunning {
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

// RequeueKeeperWork gives the running keeper work id back to the queue unstarted: it is queued
// again with no owner or start time, and the claim its owner holds on its task is released, so
// the next claim takes it up. An unknown item, one of another repository or one not running is
// an error.
func (s *Store) RequeueKeeperWork(ctx context.Context, id int64) error {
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
	if cur != KeeperWorkRunning {
		return fmt.Errorf("requeue keeper work %d (%s on %s): it is %s, not running; only a running item can be requeued", id, kind, taskID, cur)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE keeper_work SET state = ?, owner = '', started_at = NULL WHERE id = ?`,
		KeeperWorkQueued, id); err != nil {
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

// scanKeeperWork reads a row of keeperWorkCols.
func scanKeeperWork(rows *sql.Rows) (KeeperWork, error) {
	var w KeeperWork
	var queuedAt string
	var startedAt, endedAt sql.NullString
	if err := rows.Scan(&w.ID, &w.Kind, &w.TaskID, &w.Reason, &w.State, &w.Owner, &queuedAt, &startedAt, &endedAt, &w.Outcome); err != nil {
		return KeeperWork{}, err
	}
	var err error
	if w.QueuedAt, err = rowTime("keeper_work", w.ID, "queued_at", queuedAt); err != nil {
		return KeeperWork{}, err
	}
	if startedAt.Valid && startedAt.String != "" {
		if w.StartedAt, err = rowTime("keeper_work", w.ID, "started_at", startedAt.String); err != nil {
			return KeeperWork{}, err
		}
	}
	if endedAt.Valid && endedAt.String != "" {
		if w.EndedAt, err = rowTime("keeper_work", w.ID, "ended_at", endedAt.String); err != nil {
			return KeeperWork{}, err
		}
	}
	return w, nil
}
