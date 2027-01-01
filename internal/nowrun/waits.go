package nowrun

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/blockclear"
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
		budget := false
		for _, m := range budgetBlockMarks {
			if strings.Contains(t.Reason, m) {
				budget = true
			}
		}
		if budget {
			add(t.ID, t.Status, "its budget")
			continue
		}
		br, err := s.GetBranch(ctx, t.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("read the branch of %s for what clears its block: %w", t.ID, err)
		}
		c := blockclear.Of(t, br)
		why := "the operator: " + t.Reason
		if blockclear.SelfClearing(c) {
			why = blockclear.Describe(c)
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
