package store

import (
	"context"
	"fmt"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
)

// TaskAttemptStat is a task's highest attempt number, the usage summed over its attempts and
// their CPU time (known sum plus how many attempts have no recorded CPU time).
type TaskAttemptStat struct {
	MaxN  int
	Usage budget.Usage
	CPU   TaskCPU
}

// GoalTaskStamp summarises a goal's tasks: how many there are and the newest updated_at as
// stored. Any change to one of the goal's tasks changes it.
type GoalTaskStamp struct {
	Tasks        int
	MaxUpdatedAt string
}

// AllTaskDeps is the bulk form of TaskDeps: task id -> direct dependencies in plan order,
// in one query. Tasks without dependencies are absent.
func (s *Store) AllTaskDeps(ctx context.Context) (map[string][]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT task_id, depends_on FROM deps ORDER BY rowid`)
	if err != nil {
		return nil, fmt.Errorf("read task deps: %w", err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var id, dep string
		if err := rows.Scan(&id, &dep); err != nil {
			return nil, fmt.Errorf("read task deps: %w", err)
		}
		out[id] = append(out[id], dep)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read task deps: %w", err)
	}
	return out, nil
}

// TaskAttemptStats is the bulk form of MaxAttemptN and TaskUsage: per task id the highest
// attempt number and the summed usage, in one query. Tasks without attempts are absent.
func (s *Store) TaskAttemptStats(ctx context.Context) (map[string]TaskAttemptStat, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT task_id, MAX(n), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		COALESCE(SUM(cache_write_tokens),0), COALESCE(SUM(cache_read_tokens),0), COALESCE(SUM(cost_usd),0),
		COALESCE(SUM(cpu_ms),0), COUNT(cpu_ms), COUNT(*) - COUNT(cpu_ms)
		FROM attempts GROUP BY task_id`)
	if err != nil {
		return nil, fmt.Errorf("read task attempt stats: %w", err)
	}
	defer rows.Close()
	out := map[string]TaskAttemptStat{}
	for rows.Next() {
		var id string
		var st TaskAttemptStat
		var cpuMS int64
		u := &st.Usage
		if err := rows.Scan(&id, &st.MaxN, &u.InputTokens, &u.OutputTokens, &u.CacheWriteTokens, &u.CacheReadTokens, &u.CostUSD,
			&cpuMS, &st.CPU.Recorded, &st.CPU.Unknown); err != nil {
			return nil, fmt.Errorf("read task attempt stats: %w", err)
		}
		st.CPU.Known = time.Duration(cpuMS) * time.Millisecond
		out[id] = st
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read task attempt stats: %w", err)
	}
	return out, nil
}

// GoalUsages is the bulk form of GoalUsage: per goal id the usage summed over the attempts
// of its tasks, in one query. Goals without attempts are absent.
func (s *Store) GoalUsages(ctx context.Context) (map[string]budget.Usage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.goal_id, COALESCE(SUM(a.input_tokens),0), COALESCE(SUM(a.output_tokens),0),
		COALESCE(SUM(a.cache_write_tokens),0), COALESCE(SUM(a.cache_read_tokens),0), COALESCE(SUM(a.cost_usd),0)
		FROM attempts a JOIN tasks t ON t.id = a.task_id WHERE t.goal_id IS NOT NULL GROUP BY t.goal_id`)
	if err != nil {
		return nil, fmt.Errorf("read goal usages: %w", err)
	}
	defer rows.Close()
	out := map[string]budget.Usage{}
	for rows.Next() {
		var id string
		var u budget.Usage
		if err := rows.Scan(&id, &u.InputTokens, &u.OutputTokens, &u.CacheWriteTokens, &u.CacheReadTokens, &u.CostUSD); err != nil {
			return nil, fmt.Errorf("read goal usages: %w", err)
		}
		out[id] = u
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read goal usages: %w", err)
	}
	return out, nil
}

// GoalTaskStamps reads, per goal id, the number of its tasks and the newest tasks.updated_at
// as stored, in one query. Goals without tasks are absent. Compare stamps to tell whether a
// goal's tasks changed.
func (s *Store) GoalTaskStamps(ctx context.Context) (map[string]GoalTaskStamp, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT goal_id, COUNT(*), COALESCE(MAX(updated_at),'')
		FROM tasks WHERE goal_id IS NOT NULL GROUP BY goal_id`)
	if err != nil {
		return nil, fmt.Errorf("read goal task stamps: %w", err)
	}
	defer rows.Close()
	out := map[string]GoalTaskStamp{}
	for rows.Next() {
		var id string
		var st GoalTaskStamp
		if err := rows.Scan(&id, &st.Tasks, &st.MaxUpdatedAt); err != nil {
			return nil, fmt.Errorf("read goal task stamps: %w", err)
		}
		out[id] = st
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read goal task stamps: %w", err)
	}
	return out, nil
}
