package store

import (
	"context"
	"fmt"
)

// ClaimerAlive reports whether the process of c is still alive and runs c's mill command,
// judged as a claim of c would be. It lets a reader tell whether work a process recorded
// (say a combined check, which holds no claim while it waits for a gate slot) still runs.
func (s *Store) ClaimerAlive(ctx context.Context, c Claimer) (bool, error) {
	if c.Owner == "" || c.PID <= 0 {
		return false, nil
	}
	alive, err := s.claimsAlive([]TaskClaim{{Owner: c.Owner, PID: c.PID, Command: c.Command, Executable: c.Executable}})
	if err != nil {
		return false, fmt.Errorf("check process %d (mill %s): %w", c.PID, c.Command, err)
	}
	return alive[0], nil
}
