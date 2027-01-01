package nowrun

import (
	"context"
	"maps"
	"slices"

	"github.com/msidorkevich/mill/internal/store"
)

// operationRows lists every live claim on a task that has no queued or running command: the
// claiming command, its pid, and its move phase as its step, or its activity without one. The
// rows are in order of task id, so that claims of the same time always list alike.
func operationRows(ctx context.Context, s *store.Store) ([]Row, error) {
	commands, err := s.CommandQueue(ctx)
	if err != nil {
		return nil, err
	}
	claims, err := s.ClaimedTasks(ctx)
	if err != nil {
		return nil, err
	}
	hasCommand := map[string]bool{}
	for _, c := range commands {
		if c.TaskID != "" {
			hasCommand[c.TaskID] = true
		}
	}
	var out []Row
	for _, id := range slices.Sorted(maps.Keys(claims)) {
		if hasCommand[id] {
			continue
		}
		c := claims[id]
		step := c.MovePhase
		if step == "" {
			step = c.Activity
		}
		out = append(out, Row{Kind: KindOperation, TaskID: id, What: c.Command, State: step, PID: c.PID,
			Since: c.ClaimedAt})
	}
	return out, nil
}
