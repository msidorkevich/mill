package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// DropTask sets a task dropped with reason and records a task-dropped event, in one
// transaction. Only a blocked task, or a pending task that never ran an attempt, can be
// dropped, and only when every task that depends on it is landed or dropped.
func (s *Store) DropTask(ctx context.Context, id, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("drop task %s: %w", id, err)
	}
	defer tx.Rollback()
	var status, g string
	var repo Repo
	err = tx.QueryRowContext(ctx, `SELECT status, COALESCE(goal_id, ''), repo_root, repo_remote FROM tasks WHERE id = ?`, id).
		Scan(&status, &g, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("task %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("drop task %s: %w", id, err)
	}
	if err := s.otherRepo("task", id, repo); err != nil {
		return err
	}
	switch status {
	case TaskBlocked:
	case TaskPending:
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM attempts WHERE task_id = ?`, id).Scan(&n); err != nil {
			return fmt.Errorf("drop task %s: count its attempts: %w", id, err)
		}
		if n > 0 {
			return fmt.Errorf("cannot drop %s: it is pending after %d attempt(s), so it may be queued to run again; wait until it is blocked, then drop it", id, n)
		}
	case TaskRunning:
		return fmt.Errorf("cannot drop %s: it is running; stop it first, then drop it", id)
	case TaskVerified, TaskPublished, TaskCIGreen, TaskCIRed:
		return fmt.Errorf("cannot drop %s: it is %s; request changes on it or merge it instead", id, status)
	case TaskLanded:
		return fmt.Errorf("cannot drop %s: it has landed, so there is nothing to drop", id)
	case TaskFailed:
		return fmt.Errorf("cannot drop %s: it failed; retry it, and drop it if it ends blocked", id)
	case TaskDropped:
		return fmt.Errorf("cannot drop %s: it is already dropped", id)
	default:
		return fmt.Errorf("cannot drop %s: its status %q is unknown; only a blocked or never-run pending task can be dropped", id, status)
	}

	rows, err := tx.QueryContext(ctx, `SELECT t.id, t.status FROM deps d JOIN tasks t ON t.id = d.task_id
		WHERE d.depends_on = ? ORDER BY t.id`, id)
	if err != nil {
		return fmt.Errorf("drop task %s: read its dependents: %w", id, err)
	}
	var open []string
	for rows.Next() {
		var did, dstatus string
		if err := rows.Scan(&did, &dstatus); err != nil {
			rows.Close()
			return fmt.Errorf("drop task %s: read its dependents: %w", id, err)
		}
		if !Finished(dstatus) {
			open = append(open, fmt.Sprintf("%s (%s)", did, dstatus))
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("drop task %s: read its dependents: %w", id, err)
	}
	rows.Close()
	if len(open) > 0 {
		return fmt.Errorf("cannot drop %s: these tasks depend on it and are not landed or dropped: %s; drop or land them first",
			id, strings.Join(open, ", "))
	}

	if _, _, err := s.setTaskStatusTx(ctx, tx, id, TaskDropped, "", reason, statusOpts{}); err != nil {
		return fmt.Errorf("drop task %s: %w", id, err)
	}
	if err := s.appendEventTx(ctx, tx, "task-dropped", g, id,
		map[string]string{"status": TaskDropped, "from": status, "reason": reason}); err != nil {
		return err
	}
	if err := s.clearApprovalTx(ctx, tx, g, id, "task dropped: "+reason); err != nil {
		return err
	}
	if err := s.updateGoalAfterDropTx(ctx, tx, g); err != nil {
		return fmt.Errorf("drop task %s: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("drop task %s: %w", id, err)
	}
	return nil
}

// updateGoalAfterDropTx recomputes goal g inside tx after one of its tasks was dropped. A goal
// whose tasks are all dropped becomes dropped. A blocked goal with no blocked task left becomes
// done when every task is finished or verified, else approved. Other goals are left alone.
func (s *Store) updateGoalAfterDropTx(ctx context.Context, tx *sql.Tx, g string) error {
	if g == "" {
		return nil
	}
	var gstatus string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM goals WHERE id = ?`, g).Scan(&gstatus); err != nil {
		return fmt.Errorf("read goal %s: %w", g, err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, status, reason FROM tasks WHERE goal_id = ? ORDER BY id`, g)
	if err != nil {
		return fmt.Errorf("read the tasks of goal %s: %w", g, err)
	}
	defer rows.Close()
	allDropped, anyBlocked, allDone := true, false, true
	var parts []string
	for rows.Next() {
		var tid, st, reason string
		if err := rows.Scan(&tid, &st, &reason); err != nil {
			return fmt.Errorf("read the tasks of goal %s: %w", g, err)
		}
		if st == TaskDropped {
			parts = append(parts, tid+": "+reason)
		} else {
			allDropped = false
		}
		switch st {
		case TaskBlocked:
			anyBlocked = true
			allDone = false
		case TaskVerified, TaskPublished, TaskCIGreen, TaskCIRed, TaskLanded, TaskDropped:
		default:
			allDone = false
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the tasks of goal %s: %w", g, err)
	}
	rows.Close()
	switch {
	case allDropped && len(parts) > 0:
		return s.setGoalStatusTx(ctx, tx, g, GoalDropped, "every task was dropped: "+strings.Join(parts, "; "))
	case gstatus == GoalBlocked && !anyBlocked:
		if allDone {
			return s.setGoalStatusTx(ctx, tx, g, GoalDone, "")
		}
		return s.setGoalStatusTx(ctx, tx, g, GoalApproved, "")
	}
	return nil
}

// DeleteDraftGoal deletes a draft goal that has no tasks, records its id in deleted_goals (so
// it is never reused) and records a goal-deleted event.
// Any other goal is refused and left unchanged. The goal's earlier events stay, since the
// event log is append-only.
func (s *Store) DeleteDraftGoal(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("delete goal %s: %w", id, err)
	}
	defer tx.Rollback()
	var status string
	err = tx.QueryRowContext(ctx, `SELECT status FROM goals WHERE id = ?`, id).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("goal %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("delete goal %s: %w", id, err)
	}
	if status != GoalDraft {
		return fmt.Errorf("cannot delete goal %s: it is %s, and only a draft goal can be deleted; drop its unfinished tasks instead", id, status)
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE goal_id = ?`, id).Scan(&n); err != nil {
		return fmt.Errorf("delete goal %s: count its tasks: %w", id, err)
	}
	if n > 0 {
		return fmt.Errorf("cannot delete goal %s: it is a draft but has %d task(s); drop its unfinished tasks instead", id, n)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM goals WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete goal %s: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO deleted_goals (id, deleted_at) VALUES (?, ?)`, id, s.ts()); err != nil {
		return fmt.Errorf("delete goal %s: record its id as used: %w", id, err)
	}
	if err := s.appendEventTx(ctx, tx, "goal-deleted", id, "", map[string]string{"status": status}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("delete goal %s: %w", id, err)
	}
	return nil
}

// DropGoal drops goal id with reason, in one transaction: every pending or blocked task is
// dropped (a task-dropped event each), the goal becomes dropped, and a goal-dropped event is
// recorded. It returns the ids of the tasks it dropped. It refuses, and changes nothing, when
// the goal is a draft or already closed, or when any task is verified, published, ci_green,
// ci_red, running or failed: that work is unlanded and must be handled first.
func (s *Store) DropGoal(ctx context.Context, id, reason string) (dropped []string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("drop goal %s: %w", id, err)
	}
	defer tx.Rollback()
	var gstatus string
	var repo Repo
	err = tx.QueryRowContext(ctx, `SELECT status FROM goals WHERE id = ?`, id).Scan(&gstatus)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("goal %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("drop goal %s: %w", id, err)
	}
	switch {
	case gstatus == GoalDraft:
		return nil, fmt.Errorf("cannot drop goal %s: it is a draft; approve it, or delete it with its draft tasks removed", id)
	case GoalClosed(gstatus):
		return nil, fmt.Errorf("cannot drop goal %s: it is already %s", id, gstatus)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, status, repo_root, repo_remote FROM tasks WHERE goal_id = ? ORDER BY id`, id)
	if err != nil {
		return nil, fmt.Errorf("drop goal %s: read its tasks: %w", id, err)
	}
	type row struct{ id, status string }
	var open []row
	for rows.Next() {
		var t row
		if err := rows.Scan(&t.id, &t.status, &repo.Root, &repo.Remote); err != nil {
			rows.Close()
			return nil, fmt.Errorf("drop goal %s: read its tasks: %w", id, err)
		}
		if err := s.otherRepo("goal", id, repo); err != nil {
			rows.Close()
			return nil, err
		}
		switch t.status {
		case TaskPending, TaskBlocked:
			open = append(open, t)
		case TaskLanded, TaskDropped:
		case TaskRunning:
			rows.Close()
			return nil, fmt.Errorf("cannot drop goal %s: task %s is running; stop it first, then drop the goal", id, t.id)
		case TaskFailed:
			rows.Close()
			return nil, fmt.Errorf("cannot drop goal %s: task %s failed; retry it and drop it if it ends blocked, then drop the goal", id, t.id)
		case TaskVerified, TaskPublished, TaskCIGreen, TaskCIRed:
			rows.Close()
			return nil, fmt.Errorf("cannot drop goal %s: task %s is %s and holds unlanded work; merge it or request changes on it first", id, t.id, t.status)
		default:
			rows.Close()
			return nil, fmt.Errorf("cannot drop goal %s: task %s has unknown status %q; fix it first", id, t.id, t.status)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("drop goal %s: read its tasks: %w", id, err)
	}
	rows.Close()

	dropped = []string{}
	for _, t := range open {
		if _, _, err := s.setTaskStatusTx(ctx, tx, t.id, TaskDropped, "", reason, statusOpts{}); err != nil {
			return nil, fmt.Errorf("drop goal %s: drop task %s: %w", id, t.id, err)
		}
		if err := s.appendEventTx(ctx, tx, "task-dropped", id, t.id,
			map[string]string{"status": TaskDropped, "from": t.status, "reason": reason}); err != nil {
			return nil, err
		}
		if err := s.clearApprovalTx(ctx, tx, id, t.id, "task dropped: "+reason); err != nil {
			return nil, err
		}
		dropped = append(dropped, t.id)
	}
	if err := s.setGoalStatusTx(ctx, tx, id, GoalDropped, reason); err != nil {
		return nil, fmt.Errorf("drop goal %s: %w", id, err)
	}
	if err := s.appendEventTx(ctx, tx, "goal-dropped", id, "",
		map[string]any{"reason": reason, "tasks": dropped}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("drop goal %s: %w", id, err)
	}
	return dropped, nil
}
