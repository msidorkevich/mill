package store

import (
	"context"
	"fmt"
)

// EventQuery selects events for QueryEvents. The zero value lists every event of the store's
// repository.
type EventQuery struct {
	// After keeps the events with seq > After.
	After int64
	// GoalID, when set, keeps the events of the goal and of its tasks.
	GoalID string
	// TaskID, when set, keeps the events of the task.
	TaskID string
	// All lists the events of every repository, including those without a goal or task.
	All bool
	// Limit is the most events returned; <= 0 means no limit.
	Limit int
}

// QueryEvents returns the events q selects, in seq order. Unless q.All is set, a store scoped
// to a repository returns only the events whose goal or task belongs to it. It changes
// nothing.
func (s *Store) QueryEvents(ctx context.Context, q EventQuery) ([]Event, error) {
	query := `SELECT seq, at, kind, COALESCE(goal_id, ''), COALESCE(task_id, ''), data
		FROM events WHERE seq > ?`
	args := []any{q.After}
	if q.GoalID != "" {
		query += ` AND (goal_id = ? OR task_id IN (SELECT id FROM tasks WHERE goal_id = ?))`
		args = append(args, q.GoalID, q.GoalID)
	}
	if q.TaskID != "" {
		query += ` AND task_id = ?`
		args = append(args, q.TaskID)
	}
	// An unscoped store skips the condition: it would drop the events without a goal or task.
	if !q.All && s.repo.Root != "" {
		query += ` AND (goal_id IN (SELECT id FROM goals WHERE ` + s.repoCond("repo_root") + `)
			OR ` + s.repoTaskCond("task_id") + `)`
		args = s.withRepo(s.withRepo(args...)...)
	}
	query += ` ORDER BY seq`
	if q.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, q.Limit)
	}
	events, err := s.queryEvents(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query events after %d: %w", q.After, err)
	}
	return events, nil
}
