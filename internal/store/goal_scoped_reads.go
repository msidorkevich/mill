package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
)

// goalInClause returns "?,?,..." and the matching args for goalIDs.
func goalInClause(goalIDs []string) (string, []any) {
	marks := make([]string, len(goalIDs))
	args := make([]any, len(goalIDs))
	for i, id := range goalIDs {
		marks[i] = "?"
		args[i] = id
	}
	return strings.Join(marks, ","), args
}

// GoalTaskDeps is AllTaskDeps limited to the tasks of goalIDs. An empty set returns an empty
// map without running a query.
func (s *Store) GoalTaskDeps(ctx context.Context, goalIDs []string) (map[string][]string, error) {
	out := map[string][]string{}
	if len(goalIDs) == 0 {
		return out, nil
	}
	in, args := goalInClause(goalIDs)
	rows, err := s.db.QueryContext(ctx, `SELECT d.task_id, d.depends_on FROM deps d
		JOIN tasks t ON t.id = d.task_id WHERE t.goal_id IN (`+in+`) ORDER BY d.rowid`, args...)
	if err != nil {
		return nil, fmt.Errorf("read goal task deps: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, dep string
		if err := rows.Scan(&id, &dep); err != nil {
			return nil, fmt.Errorf("read goal task deps: %w", err)
		}
		out[id] = append(out[id], dep)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read goal task deps: %w", err)
	}
	return out, nil
}

// GoalAttemptStats is TaskAttemptStats limited to the tasks of goalIDs. An empty set returns
// an empty map without running a query.
func (s *Store) GoalAttemptStats(ctx context.Context, goalIDs []string) (map[string]TaskAttemptStat, error) {
	out := map[string]TaskAttemptStat{}
	if len(goalIDs) == 0 {
		return out, nil
	}
	in, args := goalInClause(goalIDs)
	rows, err := s.db.QueryContext(ctx, `SELECT a.task_id, MAX(a.n), COALESCE(SUM(a.input_tokens),0), COALESCE(SUM(a.output_tokens),0),
		COALESCE(SUM(a.cache_write_tokens),0), COALESCE(SUM(a.cache_read_tokens),0), COALESCE(SUM(a.cost_usd),0),
		COALESCE(SUM(a.cpu_ms),0), COUNT(a.cpu_ms), COUNT(*) - COUNT(a.cpu_ms)
		FROM attempts a JOIN tasks t ON t.id = a.task_id WHERE t.goal_id IN (`+in+`) GROUP BY a.task_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("read goal attempt stats: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var st TaskAttemptStat
		var cpuMS int64
		u := &st.Usage
		if err := rows.Scan(&id, &st.MaxN, &u.InputTokens, &u.OutputTokens, &u.CacheWriteTokens, &u.CacheReadTokens, &u.CostUSD,
			&cpuMS, &st.CPU.Recorded, &st.CPU.Unknown); err != nil {
			return nil, fmt.Errorf("read goal attempt stats: %w", err)
		}
		st.CPU.Known = time.Duration(cpuMS) * time.Millisecond
		out[id] = st
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read goal attempt stats: %w", err)
	}
	return out, nil
}

// UsagesOfGoals is GoalUsages limited to goalIDs. An empty set returns an empty map without
// running a query.
func (s *Store) UsagesOfGoals(ctx context.Context, goalIDs []string) (map[string]budget.Usage, error) {
	out := map[string]budget.Usage{}
	if len(goalIDs) == 0 {
		return out, nil
	}
	in, args := goalInClause(goalIDs)
	rows, err := s.db.QueryContext(ctx, `SELECT t.goal_id, COALESCE(SUM(a.input_tokens),0), COALESCE(SUM(a.output_tokens),0),
		COALESCE(SUM(a.cache_write_tokens),0), COALESCE(SUM(a.cache_read_tokens),0), COALESCE(SUM(a.cost_usd),0)
		FROM attempts a JOIN tasks t ON t.id = a.task_id WHERE t.goal_id IN (`+in+`) GROUP BY t.goal_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("read usages of goals: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var u budget.Usage
		if err := rows.Scan(&id, &u.InputTokens, &u.OutputTokens, &u.CacheWriteTokens, &u.CacheReadTokens, &u.CostUSD); err != nil {
			return nil, fmt.Errorf("read usages of goals: %w", err)
		}
		out[id] = u
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read usages of goals: %w", err)
	}
	return out, nil
}
