package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// PublishedCommitTask is a task with a recorded published commit and the status it has.
type PublishedCommitTask struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// PublishedCommitTasks lists, oldest first, the tasks of goal ("" for every goal) whose branch
// has a recorded published commit and that are neither landed nor dropped, whatever their
// status: published, running under a fixer, verified or pending after a recovery, blocked.
// These are the tasks whose review may have merged on the forge.
func (s *Store) PublishedCommitTasks(ctx context.Context, goal string) ([]PublishedCommitTask, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.id, t.status FROM tasks t JOIN branches b ON b.task_id = t.id
		WHERE b.published_sha != '' AND t.status NOT IN (?, ?) AND (? = '' OR t.goal_id = ?) AND `+s.repoCond("t.repo_root")+`
		ORDER BY t.created_at, t.id`, s.withRepo(TaskLanded, TaskDropped, goal, goal)...)
	if err != nil {
		return nil, fmt.Errorf("list the tasks with a published commit: %w", err)
	}
	defer rows.Close()
	var out []PublishedCommitTask
	for rows.Next() {
		var t PublishedCommitTask
		if err := rows.Scan(&t.ID, &t.Status); err != nil {
			return nil, fmt.Errorf("list the tasks with a published commit: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the tasks with a published commit: %w", err)
	}
	return out, nil
}

// LandMerged marks task id landed because its published commit reached the base branch,
// from whatever status it has. A status that may not become landed directly (running,
// pending) goes there through the shortest chain of allowed transitions, each recorded as a
// task-status event, all in one transaction. A running task leaves running with its
// return_status cleared: the fixer run it recorded is over, its work merged.
func (s *Store) LandMerged(ctx context.Context, id, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("land task %s: %w", id, err)
	}
	defer tx.Rollback()
	var from string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM tasks WHERE id = ?`, id).Scan(&from); err != nil {
		return fmt.Errorf("land task %s: read its status: %w", id, err)
	}
	if err := s.landTx(ctx, tx, id, from, reason); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("land task %s: %w", id, err)
	}
	return nil
}

// LandInterruptedRun is LandMerged for a running task that no live process holds, such as a
// fixer's task left running by a crash before recovery: such a task cannot be claimed
// (ClaimTasks reports it busy until it is recovered). Whether the task is busy is decided by
// its claim alone: it returns a *BusyError, changing nothing, when a live claim holds the task,
// whether or not an attempt is running. Otherwise, re-checked in the transaction that lands
// it, it deletes the dead claim, marks the attempts left running abandoned (as recovery
// does) and lands the task. landed is false when the task is no longer running.
func (s *Store) LandInterruptedRun(ctx context.Context, id, reason string) (landed bool, err error) {
	doing, err := s.interruptedRunState(ctx, s.db, id)
	if err != nil || doing == "" {
		return false, err
	}
	const claimSQL = `SELECT task_id, owner, pid, command, executable, claimed_at, activity, activity_since
		FROM task_claims WHERE task_id = ?`
	deadOwner := ""
	held, err := scanClaim(s.db.QueryRowContext(ctx, claimSQL, id))
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return false, fmt.Errorf("land task %s: read its claim: %w", id, err)
	default:
		alive, err := s.claimsAlive([]TaskClaim{held})
		if err != nil {
			return false, fmt.Errorf("land task %s: %w", id, err)
		}
		if alive[0] {
			return false, &BusyError{TaskID: id, Doing: doing}
		}
		deadOwner = held.Owner
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("land task %s: %w", id, err)
	}
	defer tx.Rollback()
	// It may have been recovered, run or claimed since the read.
	if doing, err = s.interruptedRunState(ctx, tx, id); err != nil || doing == "" {
		return false, err
	}
	now, err := scanClaim(tx.QueryRowContext(ctx, claimSQL, id))
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return false, fmt.Errorf("land task %s: read its claim: %w", id, err)
	case now.Owner != deadOwner:
		return false, &BusyError{TaskID: id, Doing: doing} // claimed since the read: live
	default:
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_claims WHERE task_id = ? AND owner = ?`, id, deadOwner); err != nil {
			return false, fmt.Errorf("land task %s: delete its dead claim: %w", id, err)
		}
	}
	// No live process runs them: the crash that left the task running ended them.
	if _, err := tx.ExecContext(ctx, `UPDATE attempts SET status = ?, ended_at = ? WHERE task_id = ? AND status = ?`,
		AttemptAbandoned, s.ts(), id, AttemptRunning); err != nil {
		return false, fmt.Errorf("land task %s: close its interrupted attempts: %w", id, err)
	}
	if err := s.landTx(ctx, tx, id, TaskRunning, reason); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("land task %s: %w", id, err)
	}
	return true, nil
}

// interruptedRunState reads what running task id is doing, as a BusyError would say it: its
// running attempt, else its phase. doing is "" when the task is not running. A task of another
// repository is an error.
func (s *Store) interruptedRunState(ctx context.Context, q rowQueryer, id string) (doing string, err error) {
	var status, phase string
	var repo Repo
	err = q.QueryRowContext(ctx, `SELECT status, phase, repo_root, repo_remote FROM tasks WHERE id = ?`, id).
		Scan(&status, &phase, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("land task %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("land task %s: %w", id, err)
	}
	if err := s.otherRepo("task", id, repo); err != nil {
		return "", err
	}
	if status != TaskRunning {
		return "", nil
	}
	var n int
	var role string
	err = q.QueryRowContext(ctx, `SELECT n, role FROM attempts WHERE task_id = ? AND status = ?
		ORDER BY id DESC LIMIT 1`, id, AttemptRunning).Scan(&n, &role)
	switch {
	case err == nil:
		return fmt.Sprintf("attempt %d (%s) running", n, role), nil
	case !errors.Is(err, sql.ErrNoRows):
		return "", fmt.Errorf("land task %s: %w", id, err)
	}
	doing = "running"
	if phase != "" {
		doing += " (" + phase + ")"
	}
	return doing, nil
}

// landTx takes task id from status from to landed inside tx through the shortest chain of
// allowed transitions, recording a task-status event for each; leaving running clears its
// return_status.
func (s *Store) landTx(ctx context.Context, tx *sql.Tx, id, from, reason string) error {
	path, err := TaskStatusPath(from, TaskLanded)
	if err != nil {
		return fmt.Errorf("land task %s: %w", id, err)
	}
	for _, to := range path {
		r := reason
		if to == TaskLanded {
			r = ""
		}
		_, g, err := s.setTaskStatusTx(ctx, tx, id, to, "", r, statusOpts{clearReturn: true})
		if err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, tx, "task-status", g, id,
			map[string]string{"status": to, "phase": "", "reason": r}); err != nil {
			return err
		}
	}
	return nil
}
