package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// claimKeeperWorkRunning is a running item read before the transaction of ClaimKeeperWork,
// with the claim its owner holds on the item's task (Owner ” when it holds none).
type claimKeeperWorkRunning struct {
	id            int64
	owner, taskID string
	claim         TaskClaim
}

// ClaimKeeperWork takes the oldest queued keeper work of the store's repository whose task has
// no live claim of another claimer and is not busy, marks it running with owner c from at,
// claims its task for c (as ClaimTasks does) and returns it. ok is false when nothing can be
// taken. A gate item whose task has a parent (a dependency) with keeper work queued or running
// is not taken until that work is done.
//
// An item running under a claimer whose process has died goes back to queued first, so the
// work of a crashed run is redone; one running under a live process is left alone. The owner
// of a running item holds the claim on its task, so its liveness is that of the claim; an
// item whose owner holds no claim on its task has lost it and counts as dead.
//
// Like ClaimTasks it judges liveness (ps) before the write transaction, and inside it acts
// only on what is unchanged since that read: a claim or item taken since then is held by a
// process that has just taken it, so it is alive.
func (s *Store) ClaimKeeperWork(ctx context.Context, c Claimer, at time.Time) (KeeperWork, bool, error) {
	return s.claimKeeperWork(ctx, c, at, true)
}

// ClaimKeeperWorkPending takes keeper work as ClaimKeeperWork does, but records only that it
// was claimed at at: its start stays unset until StartKeeperWork, so an item that waits after
// its claim (for a gate slot, say) is told apart from one whose work runs.
func (s *Store) ClaimKeeperWorkPending(ctx context.Context, c Claimer, at time.Time) (KeeperWork, bool, error) {
	return s.claimKeeperWork(ctx, c, at, false)
}

// claimKeeperWork is ClaimKeeperWork, and ClaimKeeperWorkPending when start is false.
func (s *Store) claimKeeperWork(ctx context.Context, c Claimer, at time.Time, start bool) (KeeperWork, bool, error) {
	if c.Owner == "" {
		return KeeperWork{}, false, errors.New("claim keeper work: the claimer has no owner; build it with NewClaimer")
	}
	running, held, err := s.keeperWorkClaims(ctx, c)
	if err != nil {
		return KeeperWork{}, false, err
	}
	var judge []TaskClaim
	for _, r := range running {
		if r.claim.Owner != "" {
			judge = append(judge, r.claim)
		}
	}
	judge = append(judge, held...)
	alive, err := s.claimsAlive(judge)
	if err != nil {
		return KeeperWork{}, false, fmt.Errorf("claim keeper work: %w", err)
	}
	deadClaims := map[string]string{} // task id -> owner of its claim judged dead
	var deadItems []claimKeeperWorkRunning
	i := 0
	for _, r := range running {
		if r.claim.Owner == "" {
			deadItems = append(deadItems, r)
			continue
		}
		if !alive[i] {
			deadItems = append(deadItems, r)
			deadClaims[r.taskID] = r.claim.Owner
		}
		i++
	}
	for _, h := range held {
		if !alive[i] {
			deadClaims[h.TaskID] = h.Owner
		}
		i++
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return KeeperWork{}, false, fmt.Errorf("claim keeper work: %w; check that the mill database is writable and retry", err)
	}
	defer tx.Rollback()
	for _, r := range deadItems {
		// Only the item as it was read: one finished or taken again since is left alone.
		if _, err := tx.ExecContext(ctx, `UPDATE keeper_work SET state = ?, owner = '', claimed_at = NULL, started_at = NULL,
			waiting = '' WHERE id = ? AND state = ? AND owner = ?`, KeeperWorkQueued, r.id, KeeperWorkRunning, r.owner); err != nil {
			return KeeperWork{}, false, fmt.Errorf("queue keeper work %d again, left running by a dead process: %w; check that the mill database is writable and retry", r.id, err)
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, kind, task_id FROM keeper_work
		WHERE state = ? AND `+s.repoTaskCond("task_id")+` ORDER BY queued_at, id`,
		s.withRepo(KeeperWorkQueued)...)
	if err != nil {
		return KeeperWork{}, false, fmt.Errorf("claim keeper work: list the queue: %w; check that the mill database is readable and retry", err)
	}
	type queued struct {
		id           int64
		kind, taskID string
	}
	var candidates []queued
	for rows.Next() {
		var q queued
		if err := rows.Scan(&q.id, &q.kind, &q.taskID); err != nil {
			rows.Close()
			return KeeperWork{}, false, fmt.Errorf("claim keeper work: read the queue: %w", err)
		}
		candidates = append(candidates, q)
	}
	if err := rows.Close(); err != nil {
		return KeeperWork{}, false, fmt.Errorf("claim keeper work: read the queue: %w", err)
	}
	if err := rows.Err(); err != nil {
		return KeeperWork{}, false, fmt.Errorf("claim keeper work: read the queue: %w; check that the mill database is readable and retry", err)
	}
	for _, q := range candidates {
		busy, doing, err := s.claimTaskState(ctx, tx, q.taskID)
		if err != nil {
			return KeeperWork{}, false, fmt.Errorf("claim keeper work %d: %w", q.id, err)
		}
		if busy != nil || doing != "" {
			continue // the task is worked on, or gone: not now
		}
		if q.kind == KeeperWorkGate {
			// A gate waits while a parent has keeper work queued or running: the parent is
			// about to change.
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM keeper_work w JOIN deps d ON d.depends_on = w.task_id
				WHERE d.task_id = ? AND w.state IN (?, ?)`, q.taskID, KeeperWorkQueued, KeeperWorkRunning).Scan(&n); err != nil {
				return KeeperWork{}, false, fmt.Errorf("claim keeper work %d: read the keeper work of the parents of %s: %w; check that the mill database is readable and retry", q.id, q.taskID, err)
			}
			if n > 0 {
				continue
			}
		}
		claim, err := scanClaim(tx.QueryRowContext(ctx, `SELECT task_id, owner, pid, command, executable, claimed_at, activity, activity_since
			FROM task_claims WHERE task_id = ?`, q.taskID))
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return KeeperWork{}, false, fmt.Errorf("claim keeper work %d: read the claim on %s: %w", q.id, q.taskID, err)
		case claim.Owner == c.Owner:
		case deadClaims[q.taskID] == claim.Owner:
			if _, err := tx.ExecContext(ctx, `DELETE FROM task_claims WHERE task_id = ? AND owner = ?`, q.taskID, claim.Owner); err != nil {
				return KeeperWork{}, false, fmt.Errorf("claim keeper work %d: delete the dead claim on %s: %w", q.id, q.taskID, err)
			}
		default:
			continue // held by a live claimer, or claimed since the read
		}
		claimed := at.UTC().Format(timeLayout)
		var started any // NULL until StartKeeperWork for a pending claim
		if start {
			started = claimed
		}
		if _, err := tx.ExecContext(ctx, `UPDATE keeper_work SET state = ?, owner = ?, claimed_at = ?, started_at = ?,
			waiting = '' WHERE id = ?`, KeeperWorkRunning, c.Owner, claimed, started, q.id); err != nil {
			return KeeperWork{}, false, fmt.Errorf("claim keeper work %d: %w; check that the mill database is writable and retry", q.id, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_claims (task_id, owner, pid, command, executable, claimed_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (task_id) DO UPDATE SET owner = excluded.owner, pid = excluded.pid,
			command = excluded.command, executable = excluded.executable, claimed_at = excluded.claimed_at,
			activity = '', activity_since = NULL`,
			q.taskID, c.Owner, c.PID, c.Command, c.Executable, s.ts()); err != nil {
			return KeeperWork{}, false, fmt.Errorf("claim keeper work %d: claim task %s: %w; check that the mill database is writable and retry", q.id, q.taskID, err)
		}
		w, err := readKeeperWork(ctx, tx, q.id)
		if err != nil {
			return KeeperWork{}, false, fmt.Errorf("claim keeper work %d: %w", q.id, err)
		}
		if err := tx.Commit(); err != nil {
			return KeeperWork{}, false, fmt.Errorf("claim keeper work %d: %w; check that the mill database is writable and retry", q.id, err)
		}
		return w, true, nil
	}
	// Nothing to take, but items of dead processes may have been queued again.
	if err := tx.Commit(); err != nil {
		return KeeperWork{}, false, fmt.Errorf("claim keeper work: %w; check that the mill database is writable and retry", err)
	}
	return KeeperWork{}, false, nil
}

// keeperWorkClaims reads, for ClaimKeeperWork by c, the running keeper work of the store's
// repository with the claim each owner holds on its task, and the claims of other owners than
// c on the tasks of queued items.
func (s *Store) keeperWorkClaims(ctx context.Context, c Claimer) ([]claimKeeperWorkRunning, []TaskClaim, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT w.id, w.owner, w.task_id,
		COALESCE(c.task_id, ''), COALESCE(c.owner, ''), COALESCE(c.pid, 0), COALESCE(c.command, ''),
		COALESCE(c.executable, '')
		FROM keeper_work w LEFT JOIN task_claims c ON c.task_id = w.task_id AND c.owner = w.owner
		WHERE w.state = ? AND `+s.repoTaskCond("w.task_id")+` ORDER BY w.id`,
		s.withRepo(KeeperWorkRunning)...)
	if err != nil {
		return nil, nil, fmt.Errorf("claim keeper work: list the running items: %w; check that the mill database is readable and retry", err)
	}
	var running []claimKeeperWorkRunning
	for rows.Next() {
		var r claimKeeperWorkRunning
		if err := rows.Scan(&r.id, &r.owner, &r.taskID, &r.claim.TaskID, &r.claim.Owner, &r.claim.PID,
			&r.claim.Command, &r.claim.Executable); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("claim keeper work: read the running items: %w", err)
		}
		running = append(running, r)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, fmt.Errorf("claim keeper work: read the running items: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("claim keeper work: read the running items: %w; check that the mill database is readable and retry", err)
	}

	rows, err = s.db.QueryContext(ctx, `SELECT DISTINCT c.task_id, c.owner, c.pid, c.command, c.executable
		FROM task_claims c JOIN keeper_work w ON w.task_id = c.task_id
		WHERE w.state = ? AND c.owner != ? AND `+s.repoTaskCond("w.task_id")+` ORDER BY c.task_id`,
		s.withRepo(KeeperWorkQueued, c.Owner)...)
	if err != nil {
		return nil, nil, fmt.Errorf("claim keeper work: list the claims on queued work: %w; check that the mill database is readable and retry", err)
	}
	defer rows.Close()
	var held []TaskClaim
	for rows.Next() {
		var h TaskClaim
		if err := rows.Scan(&h.TaskID, &h.Owner, &h.PID, &h.Command, &h.Executable); err != nil {
			return nil, nil, fmt.Errorf("claim keeper work: read the claims on queued work: %w", err)
		}
		held = append(held, h)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("claim keeper work: read the claims on queued work: %w; check that the mill database is readable and retry", err)
	}
	return running, held, nil
}

// readKeeperWork reads keeper work id through tx.
func readKeeperWork(ctx context.Context, tx *sql.Tx, id int64) (KeeperWork, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+keeperWorkCols+` FROM keeper_work WHERE id = ?`, id)
	if err != nil {
		return KeeperWork{}, fmt.Errorf("read keeper work %d: %w", id, err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return KeeperWork{}, fmt.Errorf("read keeper work %d: %w", id, err)
		}
		return KeeperWork{}, fmt.Errorf("read keeper work %d: %w", id, ErrNotFound)
	}
	w, err := scanKeeperWork(rows)
	if err != nil {
		return KeeperWork{}, fmt.Errorf("read keeper work %d: %w", id, err)
	}
	return w, nil
}
