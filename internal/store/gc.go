package store

import (
	"context"
	"fmt"
	"time"
)

// GoalDeleted is the status GCGoals reports for a draft goal that was deleted: its row is
// gone and only its id and deletion time remain in deleted_goals.
const GoalDeleted = "deleted"

// GCTask is a task as `mill gc` sees it: whether its directories (worktree, run logs) may be
// removed, and if not, why.
type GCTask struct {
	ID     string
	GoalID string // '' for a goal-less task
	Status string
	// SettledAt is when the task landed or was dropped: tasks.updated_at, which the status
	// change to landed or dropped sets. A later change to the task (its reason, say) moves it
	// forward, which only delays removal. Zero for a task that is neither landed nor dropped.
	SettledAt time.Time
	Claimed   bool   // a live claim holds the task (the liveness rule of ClaimedTasks)
	Removable bool   // landed or dropped before the cutoff, and no live claim holds it
	Reason    string // why the task is not removable; '' when Removable
}

// GCTasks returns every task of the store's repository with whether gc may remove it. A task
// is Removable only when it is landed or dropped, settled before cutoff and no live claim
// holds it; every other task is returned with Removable false and the reason, so the caller
// can protect its directories. Claim liveness is judged as ClaimedTasks judges it.
func (s *Store) GCTasks(ctx context.Context, cutoff time.Time) ([]GCTask, error) {
	claims, err := s.ClaimedTasks(ctx)
	if err != nil {
		return nil, fmt.Errorf("list tasks for gc: %w; nothing was removed, run gc again", err)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, COALESCE(goal_id, ''), status, updated_at
		FROM tasks WHERE `+s.repoCond("repo_root")+` ORDER BY id`, s.repoArgs()...)
	if err != nil {
		return nil, fmt.Errorf("list tasks for gc: %w; nothing was removed, run gc again", err)
	}
	defer rows.Close()
	var out []GCTask
	for rows.Next() {
		var t GCTask
		var updated string
		if err := rows.Scan(&t.ID, &t.GoalID, &t.Status, &updated); err != nil {
			return nil, fmt.Errorf("list tasks for gc: %w; nothing was removed, run gc again", err)
		}
		c, claimed := claims[t.ID]
		t.Claimed = claimed
		switch {
		case !Finished(t.Status):
			t.Reason = "task is " + t.Status + ", not landed or dropped"
		default:
			at, err := parseTime(updated)
			if err != nil {
				return nil, fmt.Errorf("task %s has an unreadable settle time %q: %w; fix tasks.updated_at or leave the task out of gc", t.ID, updated, err)
			}
			t.SettledAt = at
			switch {
			case claimed:
				t.Reason = claimedBy(c)
			case !at.Before(cutoff):
				t.Reason = fmt.Sprintf("%s at %s, not before the cutoff %s", t.Status, at.UTC().Format(time.RFC3339), cutoff.UTC().Format(time.RFC3339))
			default:
				t.Removable = true
			}
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list tasks for gc: %w; nothing was removed, run gc again", err)
	}
	return out, nil
}

// GCGoal is a goal as `mill gc` sees it.
type GCGoal struct {
	ID     string
	Status string    // a goal status, or GoalDeleted
	Since  time.Time // when the goal reached Status: goals.updated_at, or deleted_goals.deleted_at
	// CreatedAt is when the goal and its draft plan were recorded; zero for a deleted goal.
	// The store records no plan directory: plan logs under .mill/runs/plans/ are not tied to
	// a goal by any stored data, so a caller must not attribute one to a goal.
	CreatedAt time.Time
}

// GCGoals returns every goal of the store's repository with its status and the time it
// reached it (goals.updated_at, which every status change sets), followed by the deleted
// draft goals with status GoalDeleted. deleted_goals has no repository column, so a store
// scoped to a repository still lists the deleted goals of every repository.
func (s *Store) GCGoals(ctx context.Context) ([]GCGoal, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, status, updated_at, created_at FROM goals
		WHERE `+s.repoCond("repo_root")+`
		UNION ALL SELECT id, ?, deleted_at, '' FROM deleted_goals
		WHERE id NOT IN (SELECT id FROM goals)
		ORDER BY 1`, append(s.repoArgs(), GoalDeleted)...)
	if err != nil {
		return nil, fmt.Errorf("list goals for gc: %w; nothing was removed, run gc again", err)
	}
	defer rows.Close()
	var out []GCGoal
	for rows.Next() {
		var g GCGoal
		var since, created string
		if err := rows.Scan(&g.ID, &g.Status, &since, &created); err != nil {
			return nil, fmt.Errorf("list goals for gc: %w; nothing was removed, run gc again", err)
		}
		if g.Since, err = parseTime(since); err != nil {
			return nil, fmt.Errorf("goal %s has an unreadable status time %q: %w; fix the stored time or leave the goal out of gc", g.ID, since, err)
		}
		if created != "" {
			if g.CreatedAt, err = parseTime(created); err != nil {
				return nil, fmt.Errorf("goal %s has an unreadable created_at %q: %w; fix the stored time or leave the goal out of gc", g.ID, created, err)
			}
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list goals for gc: %w; nothing was removed, run gc again", err)
	}
	return out, nil
}

// gateResultsBeforeQuery counts the gate_results rows passed before a cutoff and sums the
// bytes of their result JSON.
const gateResultsBeforeQuery = `SELECT COUNT(*), COALESCE(SUM(length(CAST(result AS BLOB))), 0)
	FROM gate_results WHERE passed_at < ?`

// GateResultsBefore counts the stored passed gates with passed_at before cutoff and sums the
// byte length of their result JSON, deleting nothing (for gc --dry-run). gate_results is not
// repo-scoped (a passed gate is keyed by tree and fingerprint and reused across tasks), so
// it covers the rows of every repository sharing the database.
func (s *Store) GateResultsBefore(ctx context.Context, cutoff time.Time) (rows int, bytes int64, err error) {
	if err := s.db.QueryRowContext(ctx, gateResultsBeforeQuery, cutoff.UTC().Format(timeLayout)).Scan(&rows, &bytes); err != nil {
		return 0, 0, fmt.Errorf("count passed gates before %s: %w", cutoff.UTC().Format(time.RFC3339), err)
	}
	return rows, bytes, nil
}

// DeleteGateResultsBefore deletes the stored passed gates GateResultsBefore counts, in one
// transaction, and returns their row count and result bytes. A later gate on a deleted tree
// and fingerprint runs again. Like GateResultsBefore it covers every repository's rows, as
// gate_results is not repo-scoped. Nothing else (backups, events) is touched.
func (s *Store) DeleteGateResultsBefore(ctx context.Context, cutoff time.Time) (rows int, bytes int64, err error) {
	at := cutoff.UTC().Format(timeLayout)
	fail := func(err error) (int, int64, error) {
		return 0, 0, fmt.Errorf("delete passed gates before %s: %w; nothing was deleted, run gc again", cutoff.UTC().Format(time.RFC3339), err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx, gateResultsBeforeQuery, at).Scan(&rows, &bytes); err != nil {
		return fail(err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM gate_results WHERE passed_at < ?`, at)
	if err != nil {
		return fail(err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fail(err)
	} else if int(n) != rows {
		return fail(fmt.Errorf("counted %d rows but deleted %d", rows, n))
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return rows, bytes, nil
}
