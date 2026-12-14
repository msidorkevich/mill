package store

import (
	"context"
	"fmt"
)

// GateWaitingForLoad reports whether a gate of the store's repository waits for the machine
// load: a task holds a live claim whose activity is PhaseLoadWait, or runs in phase
// PhaseLoadWait under a live claim. A claim whose process has died does not count. Liveness
// is judged only for the claims that would count, outside any transaction.
func (s *Store) GateWaitingForLoad(ctx context.Context) (bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT c.task_id, c.owner, c.pid, c.command, c.executable, c.claimed_at, c.activity, c.activity_since
		FROM task_claims c JOIN tasks t ON t.id = c.task_id
		WHERE (c.activity = ? OR (t.status = ? AND t.phase = ?)) AND `+s.repoTaskCond("c.task_id")+`
		ORDER BY c.task_id`,
		s.withRepo(PhaseLoadWait, TaskRunning, PhaseLoadWait)...)
	if err != nil {
		return false, fmt.Errorf("check for a gate waiting for load: %w", err)
	}
	var waiting []TaskClaim
	for rows.Next() {
		c, err := scanClaim(rows)
		if err != nil {
			rows.Close()
			return false, fmt.Errorf("check for a gate waiting for load: %w", err)
		}
		waiting = append(waiting, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, fmt.Errorf("check for a gate waiting for load: %w", err)
	}
	if len(waiting) == 0 {
		return false, nil
	}
	alive, err := s.claimsAlive(waiting)
	if err != nil {
		return false, fmt.Errorf("check for a gate waiting for load: %w", err)
	}
	for _, a := range alive {
		if a {
			return true, nil
		}
	}
	return false, nil
}
