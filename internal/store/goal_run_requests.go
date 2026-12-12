package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrGoalRunClosed is returned by RequestGoalRun when the run it names has closed: nothing
// will read the request, so none is recorded.
var ErrGoalRunClosed = errors.New("the run has closed")

// GoalRunRequest asks the running scheduler with RunID to take a goal into its run.
type GoalRunRequest struct {
	ID          int64
	RepoRoot    string
	GoalID      string
	RunID       string
	RequestedAt time.Time
}

const goalRunRequestCols = `id, repo_root, goal_id, run_id, requested_at`

type goalRunQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// queryGoalRunRequests reads the goal run requests of the store's repository that match cond
// (an SQL condition with its args), oldest first.
func (s *Store) queryGoalRunRequests(ctx context.Context, q goalRunQuerier, cond string, args ...any) ([]GoalRunRequest, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+goalRunRequestCols+` FROM goal_run_requests
		WHERE `+s.repoCond("repo_root")+` AND `+cond+` ORDER BY id`, append(s.repoArgs(), args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GoalRunRequest
	for rows.Next() {
		var r GoalRunRequest
		var at string
		if err := rows.Scan(&r.ID, &r.RepoRoot, &r.GoalID, &r.RunID, &at); err != nil {
			return nil, err
		}
		if r.RequestedAt, err = time.Parse(timeLayout, at); err != nil {
			return nil, fmt.Errorf("goal run request %d: bad time %q: %w", r.ID, at, err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RequestGoalRun records a request that the run runID take goal into its run, for the store's
// repository. A second open request for the same goal and run returns the existing one. It
// returns ErrGoalRunClosed, recording nothing, when runID has closed.
func (s *Store) RequestGoalRun(ctx context.Context, goal, runID string) (GoalRunRequest, error) {
	fail := func(err error) (GoalRunRequest, error) {
		return GoalRunRequest{}, fmt.Errorf("record the run request of goal %s for run %s: %w; check that the mill database is writable and retry", goal, runID, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback()
	var closed int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM goal_run_closed WHERE `+s.repoCond("repo_root")+` AND run_id = ?`,
		append(s.repoArgs(), runID)...).Scan(&closed); err != nil {
		return fail(err)
	}
	if closed > 0 {
		return GoalRunRequest{}, fmt.Errorf("record the run request of goal %s for run %s: %w; start a new run for the goal instead", goal, runID, ErrGoalRunClosed)
	}
	existing, err := s.queryGoalRunRequests(ctx, tx, `goal_id = ? AND run_id = ?`, goal, runID)
	if err != nil {
		return fail(err)
	}
	if len(existing) > 0 {
		return existing[0], nil
	}
	at := s.now()
	res, err := tx.ExecContext(ctx, `INSERT INTO goal_run_requests (repo_root, goal_id, run_id, requested_at) VALUES (?, ?, ?, ?)`,
		s.repo.Root, goal, runID, watchTime(at))
	if err != nil {
		return fail(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return GoalRunRequest{ID: id, RepoRoot: s.repo.Root, GoalID: goal, RunID: runID, RequestedAt: at}, nil
}

// GoalRunRequests lists the open requests of run runID in the store's repository, oldest
// first, without consuming them.
func (s *Store) GoalRunRequests(ctx context.Context, runID string) ([]GoalRunRequest, error) {
	out, err := s.queryGoalRunRequests(ctx, s.db, `run_id = ?`, runID)
	if err != nil {
		return nil, fmt.Errorf("read the goal run requests of run %s: %w; check that the mill database is readable and retry", runID, err)
	}
	return out, nil
}

// TakeGoalRunRequests deletes and returns, in one transaction, the requests of run runID
// (taken) and the requests of the repository made for any other run (stale: their run has
// ended, because only one run holds the lock).
func (s *Store) TakeGoalRunRequests(ctx context.Context, runID string) (taken, stale []GoalRunRequest, err error) {
	fail := func(err error) ([]GoalRunRequest, []GoalRunRequest, error) {
		return nil, nil, fmt.Errorf("consume the goal run requests of run %s: %w; check that the mill database is writable and retry", runID, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback()
	all, err := s.queryGoalRunRequests(ctx, tx, `1 = 1`)
	if err != nil {
		return fail(err)
	}
	if len(all) == 0 {
		return nil, nil, nil
	}
	for _, r := range all {
		if _, err := tx.ExecContext(ctx, `DELETE FROM goal_run_requests WHERE id = ?`, r.ID); err != nil {
			return fail(fmt.Errorf("delete request %d of goal %s: %w", r.ID, r.GoalID, err))
		}
		if r.RunID == runID {
			taken = append(taken, r)
		} else {
			stale = append(stale, r)
		}
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return taken, stale, nil
}

// CloseGoalRun closes run runID so no request can be added to it. When runID has open
// requests it returns them and closes nothing, so the run takes them first; otherwise it
// records runID as closed and returns none.
func (s *Store) CloseGoalRun(ctx context.Context, runID string) (pending []GoalRunRequest, err error) {
	fail := func(err error) ([]GoalRunRequest, error) {
		return nil, fmt.Errorf("close run %s to goal run requests: %w; check that the mill database is writable and retry", runID, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback()
	open, err := s.queryGoalRunRequests(ctx, tx, `run_id = ?`, runID)
	if err != nil {
		return fail(err)
	}
	if len(open) > 0 {
		return open, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO goal_run_closed (repo_root, run_id, closed_at) VALUES (?, ?, ?)`,
		s.repo.Root, runID, watchTime(s.now())); err != nil {
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return nil, nil
}
