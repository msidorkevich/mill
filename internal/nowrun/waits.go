package nowrun

import (
	"context"
	"strings"

	"github.com/msidorkevich/mill/internal/store"
)

// budgetBlockMarks are in the block reason of a task its task or goal budget blocks (see the
// pipeline's budget block reason).
var budgetBlockMarks = []string{"task budget cannot cover", "goal budget exhausted for"}

// waitRows lists one row for each task that waits: a pending or published (published, ci-green
// or ci-red) task with a wait reason, a blocked task (on its budget or on the operator), and a
// task whose claim waits for a gate slot. A task gets at most one row, the first of these.
func waitRows(ctx context.Context, s *store.Store) ([]Row, error) {
	var out []Row
	seen := map[string]bool{}
	add := func(id, status, why string) {
		if seen[id] {
			return
		}
		seen[id] = true
		out = append(out, Row{Kind: KindWait, TaskID: id, State: status, Waits: why})
	}
	pending, err := s.TaskSummaries(ctx, store.TaskPending)
	if err != nil {
		return nil, err
	}
	published, err := s.PublishedSummaries(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range append(pending, published...) {
		if t.WaitReason != "" {
			add(t.ID, t.Status, t.WaitReason)
		}
	}
	blocked, err := s.TaskSummaries(ctx, store.TaskBlocked)
	if err != nil {
		return nil, err
	}
	for _, sum := range blocked {
		if seen[sum.ID] {
			continue
		}
		t, err := s.GetTask(ctx, sum.ID)
		if err != nil {
			return nil, err
		}
		why := "the operator: " + t.Reason
		for _, m := range budgetBlockMarks {
			if strings.Contains(t.Reason, m) {
				why = "its budget"
			}
		}
		add(t.ID, t.Status, why)
	}
	claims, err := s.ClaimedTasks(ctx)
	if err != nil {
		return nil, err
	}
	for id, c := range claims {
		if c.MovePhase == store.MovePhaseWaitingForSlot {
			add(id, "", "a gate slot")
		}
	}
	return out, nil
}
