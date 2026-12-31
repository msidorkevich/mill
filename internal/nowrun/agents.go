package nowrun

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/store"
)

// agentRows lists every running agent attempt.
func agentRows(ctx context.Context, s *store.Store) ([]Row, error) {
	attempts, err := s.RunningAttempts(ctx)
	if err != nil {
		return nil, err
	}
	var out []Row
	for _, a := range attempts {
		out = append(out, Row{Kind: KindAgent, TaskID: a.TaskID, What: a.Role, State: fmt.Sprintf("#%d", a.N),
			PID: a.PID, Since: a.StartedAt})
	}
	return out, nil
}
