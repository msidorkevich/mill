package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// RetryRequest asks the repository's running scheduler to put the blocked and failed tasks of
// a goal back to pending and run them, as `mill run <goal> --retry-blocked` does. A request
// with a TaskID covers only that task of GoalID.
type RetryRequest struct {
	ID          int64
	RepoRoot    string
	GoalID      string // '' = every goal the scheduler runs
	TaskID      string // '' = every blocked and failed task of the goal
	RequestedAt time.Time
}

const retryRequestCols = `id, repo_root, goal_id, task_id, requested_at`

// RequestRetry records a retry request for goal ("" for every goal the running scheduler runs)
// of the store's repository.
func (s *Store) RequestRetry(ctx context.Context, goal string) (RetryRequest, error) {
	at := s.now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO retry_requests (repo_root, goal_id, requested_at) VALUES (?, ?, ?)`,
		s.repo.Root, goal, watchTime(at))
	if err != nil {
		return RetryRequest{}, fmt.Errorf("record the retry request of %s: %w; check that the mill database is writable and retry", retryTarget(goal), err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return RetryRequest{}, fmt.Errorf("record the retry request of %s: %w; check that the mill database is writable and retry", retryTarget(goal), err)
	}
	return RetryRequest{ID: id, RepoRoot: s.repo.Root, GoalID: goal, RequestedAt: at}, nil
}

// RequestTaskRetry records a retry request for task taskID alone, of the store's repository,
// with the task's goal. An unknown task, a task without a goal and a task of another
// repository are refused.
func (s *Store) RequestTaskRetry(ctx context.Context, taskID string) (RetryRequest, error) {
	t, err := s.GetTask(ctx, taskID)
	var other *OtherRepoError
	switch {
	case errors.Is(err, ErrNotFound):
		return RetryRequest{}, fmt.Errorf("record the retry request of task %s: %w; see mill status for the tasks", taskID, err)
	case errors.As(err, &other):
		return RetryRequest{}, fmt.Errorf("record the retry request of task %s: %w", taskID, err)
	case err != nil:
		return RetryRequest{}, fmt.Errorf("record the retry request of task %s: %w; check that the mill database is readable and retry", taskID, err)
	}
	if t.GoalID == "" {
		return RetryRequest{}, fmt.Errorf("record the retry request of task %s: the task belongs to no goal; retry a task of a goal", taskID)
	}
	at := s.now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO retry_requests (repo_root, goal_id, task_id, requested_at) VALUES (?, ?, ?, ?)`,
		s.repo.Root, t.GoalID, taskID, watchTime(at))
	if err != nil {
		return RetryRequest{}, fmt.Errorf("record the retry request of task %s: %w; check that the mill database is writable and retry", taskID, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return RetryRequest{}, fmt.Errorf("record the retry request of task %s: %w; check that the mill database is writable and retry", taskID, err)
	}
	return RetryRequest{ID: id, RepoRoot: s.repo.Root, GoalID: t.GoalID, TaskID: taskID, RequestedAt: at}, nil
}

// RetryRequests lists the retry requests of the store's repository not consumed yet, oldest
// first, without consuming them.
func (s *Store) RetryRequests(ctx context.Context) ([]RetryRequest, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+retryRequestCols+` FROM retry_requests
		WHERE `+s.repoCond("repo_root")+` ORDER BY id`, s.repoArgs()...)
	if err != nil {
		return nil, fmt.Errorf("read the retry requests: %w; check that the mill database is readable and retry", err)
	}
	defer rows.Close()
	var out []RetryRequest
	for rows.Next() {
		var r RetryRequest
		var at string
		if err := rows.Scan(&r.ID, &r.RepoRoot, &r.GoalID, &r.TaskID, &at); err != nil {
			return nil, fmt.Errorf("read the retry requests: %w", err)
		}
		if r.RequestedAt, err = time.Parse(timeLayout, at); err != nil {
			return nil, fmt.Errorf("read retry request %d: bad time %q: %w", r.ID, at, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the retry requests: %w; check that the mill database is readable and retry", err)
	}
	return out, nil
}

// TakeRetryRequests consumes the retry requests of the store's repository that match: it
// deletes them and returns them, oldest first, in one transaction, so each request is
// returned to exactly one caller.
func (s *Store) TakeRetryRequests(ctx context.Context, match func(RetryRequest) bool) ([]RetryRequest, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("consume the retry requests: %w; check that the mill database is writable and retry", err)
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT `+retryRequestCols+` FROM retry_requests
		WHERE `+s.repoCond("repo_root")+` ORDER BY id`, s.repoArgs()...)
	if err != nil {
		return nil, fmt.Errorf("consume the retry requests: %w; check that the mill database is readable and retry", err)
	}
	var all []RetryRequest
	for rows.Next() {
		var r RetryRequest
		var at string
		if err := rows.Scan(&r.ID, &r.RepoRoot, &r.GoalID, &r.TaskID, &at); err != nil {
			rows.Close()
			return nil, fmt.Errorf("consume the retry requests: %w", err)
		}
		if r.RequestedAt, err = time.Parse(timeLayout, at); err != nil {
			rows.Close()
			return nil, fmt.Errorf("consume retry request %d: bad time %q: %w", r.ID, at, err)
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("consume the retry requests: %w", err)
	}
	rows.Close()
	var out []RetryRequest
	for _, r := range all {
		if match != nil && !match(r) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM retry_requests WHERE id = ?`, r.ID); err != nil {
			return nil, fmt.Errorf("consume retry request %d of %s: %w; check that the mill database is writable and retry", r.ID, r.target(), err)
		}
		out = append(out, r)
	}
	if len(out) == 0 {
		return nil, nil
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("consume the retry requests: %w; check that the mill database is writable and retry", err)
	}
	return out, nil
}

// target names what r covers.
func (r RetryRequest) target() string {
	if r.TaskID != "" {
		return "task " + r.TaskID
	}
	return retryTarget(r.GoalID)
}

// retryTarget names what a retry request of goal covers.
func retryTarget(goal string) string {
	if goal == "" {
		return "every goal"
	}
	return "goal " + goal
}
