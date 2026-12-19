package store

import (
	"context"
	"fmt"
	"time"
)

// TaskCPU is the CPU time of a task's attempts: Known sums the attempts whose CPU time was
// recorded, Unknown counts the attempts whose CPU time was not.
type TaskCPU struct {
	Known    time.Duration
	Recorded int
	Unknown  int
}

// Complete reports whether every attempt counted has a recorded CPU time, so Known is the
// whole of the task's CPU time.
func (c TaskCPU) Complete() bool { return c.Unknown == 0 }

// SetAttemptCPU records the CPU time attempt id used. A negative time is refused: CPU time
// that cannot be measured stays unknown rather than being stored as a number.
func (s *Store) SetAttemptCPU(ctx context.Context, id int64, cpu time.Duration) error {
	if cpu < 0 {
		return fmt.Errorf("record CPU time of attempt %d: %s is negative; leave the CPU time unrecorded when it cannot be measured", id, cpu)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE attempts SET cpu_ms = ? WHERE id = ?`, cpu.Milliseconds(), id)
	if err != nil {
		return fmt.Errorf("record CPU time of attempt %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("record CPU time of attempt %d: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("record CPU time of attempt %d: %w", id, ErrNotFound)
	}
	return nil
}

// TaskCPUTime sums the recorded CPU time of a task's attempts and counts the attempts whose
// CPU time is unknown. A task without attempts has the zero TaskCPU.
func (s *Store) TaskCPUTime(ctx context.Context, taskID string) (TaskCPU, error) {
	var c TaskCPU
	var ms int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(cpu_ms), 0), COUNT(cpu_ms), COUNT(*) - COUNT(cpu_ms)
		FROM attempts WHERE task_id = ?`, taskID).Scan(&ms, &c.Recorded, &c.Unknown); err != nil {
		return TaskCPU{}, fmt.Errorf("read CPU time of task %s: %w", taskID, err)
	}
	c.Known = time.Duration(ms) * time.Millisecond
	return c, nil
}

// TaskCPUTimes is the bulk form of TaskCPUTime: per task id the CPU time of its attempts, in
// one query. Tasks without attempts are absent.
func (s *Store) TaskCPUTimes(ctx context.Context) (map[string]TaskCPU, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT task_id, COALESCE(SUM(cpu_ms), 0), COUNT(cpu_ms), COUNT(*) - COUNT(cpu_ms)
		FROM attempts GROUP BY task_id`)
	if err != nil {
		return nil, fmt.Errorf("read CPU time of tasks: %w", err)
	}
	defer rows.Close()
	out := map[string]TaskCPU{}
	for rows.Next() {
		var id string
		var ms int64
		var c TaskCPU
		if err := rows.Scan(&id, &ms, &c.Recorded, &c.Unknown); err != nil {
			return nil, fmt.Errorf("read CPU time of tasks: %w", err)
		}
		c.Known = time.Duration(ms) * time.Millisecond
		out[id] = c
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read CPU time of tasks: %w", err)
	}
	return out, nil
}
