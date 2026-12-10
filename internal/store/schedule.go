package store

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
)

// Schedule is the work the scheduler may run.
type Schedule struct {
	// Goals are the approved, running and blocked goals, and done goals with an unfinished
	// task, oldest first. Draft and landed goals are never listed.
	Goals []Goal
	// Tasks are every task of Goals in plan order, followed by the pending single tasks (tasks
	// without a goal), oldest first.
	Tasks []Task
	// Deps are the direct dependencies of each task in Tasks, in plan order.
	Deps map[string][]string
}

// scheduleQueries counts the queries ScheduleCandidates issues, per store. Only the package's
// tests register a store in it; for any other store nothing is counted.
var scheduleQueries sync.Map // *Store -> *atomic.Int64

// scheduleQuery runs one query of ScheduleCandidates and counts it.
func (s *Store) scheduleQuery(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	if c, ok := scheduleQueries.Load(s); ok {
		c.(*atomic.Int64).Add(1)
	}
	return s.db.QueryContext(ctx, q, args...)
}

// scheduleGoalStatuses are the statuses of the goals whose tasks the scheduler may run.
var scheduleGoalStatuses = []any{GoalApproved, GoalRunning, GoalBlocked, GoalDone}

// ScheduleCandidates reads the goals and tasks the scheduler may run. It changes nothing. It
// issues the same number of queries however many goals and tasks there are.
func (s *Store) ScheduleCandidates(ctx context.Context) (Schedule, error) {
	// goalCond keeps the goals of the scheduled statuses that ListGoals would list.
	goalCond := `status IN (?, ?, ?, ?) AND (? = '' OR repo_root = ?)`
	goalArgs := append(append([]any{}, scheduleGoalStatuses...), s.repo.Root, s.repo.Root)

	rows, err := s.scheduleQuery(ctx, `SELECT `+goalCols+` FROM goals WHERE `+goalCond+` ORDER BY rowid`, goalArgs...)
	if err != nil {
		return Schedule{}, fmt.Errorf("list goals to schedule: %w", err)
	}
	var goals []Goal
	for rows.Next() {
		g, err := scanGoal(rows)
		if err != nil {
			rows.Close()
			return Schedule{}, fmt.Errorf("list goals to schedule: %w", err)
		}
		goals = append(goals, g)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return Schedule{}, fmt.Errorf("list goals to schedule: %w", err)
	}
	rows.Close()

	// One query reads the tasks of those goals, in goal order then plan (insertion) order,
	// followed by the pending single tasks of this repository, oldest first.
	args := append(append([]any{}, goalArgs...), s.withRepo(TaskPending)...)
	rows, err = s.scheduleQuery(ctx, `SELECT `+taskCols+` FROM tasks
		WHERE goal_id IN (SELECT id FROM goals WHERE `+goalCond+`)
			OR ((goal_id IS NULL OR goal_id = '') AND status = ? AND `+s.repoCond("repo_root")+`)
		ORDER BY CASE WHEN goal_id IS NULL OR goal_id = '' THEN 1 ELSE 0 END,
			(SELECT g.rowid FROM goals g WHERE g.id = tasks.goal_id), rowid`, args...)
	if err != nil {
		return Schedule{}, fmt.Errorf("list tasks to schedule: %w", err)
	}
	byGoal := map[string][]Task{}
	var single []Task
	for rows.Next() {
		t, err := s.scanTask(rows)
		if err != nil {
			rows.Close()
			return Schedule{}, fmt.Errorf("list tasks to schedule: %w", err)
		}
		if t.GoalID == "" {
			single = append(single, t)
		} else {
			byGoal[t.GoalID] = append(byGoal[t.GoalID], t)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return Schedule{}, fmt.Errorf("list tasks to schedule: %w", err)
	}
	rows.Close()

	out := Schedule{Deps: map[string][]string{}}
	for _, g := range goals {
		tasks := byGoal[g.ID]
		if g.Status == GoalDone {
			unfinished := false
			for _, t := range tasks {
				if !Done(t.Status) && t.Status != TaskDropped {
					unfinished = true
					break
				}
			}
			if !unfinished {
				continue
			}
		}
		out.Goals = append(out.Goals, g)
		out.Tasks = append(out.Tasks, tasks...)
	}
	out.Tasks = append(out.Tasks, single...)

	listed := map[string]bool{}
	for _, t := range out.Tasks {
		listed[t.ID] = true
	}
	rows, err = s.scheduleQuery(ctx, `SELECT task_id, depends_on FROM deps ORDER BY rowid`)
	if err != nil {
		return Schedule{}, fmt.Errorf("list task dependencies: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, dep string
		if err := rows.Scan(&id, &dep); err != nil {
			return Schedule{}, fmt.Errorf("list task dependencies: %w", err)
		}
		if listed[id] {
			out.Deps[id] = append(out.Deps[id], dep)
		}
	}
	if err := rows.Err(); err != nil {
		return Schedule{}, fmt.Errorf("list task dependencies: %w", err)
	}
	return out, nil
}
