package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/msidorkevich/mill/internal/store"
)

// takeFlakyFixGoals adds the flaky-fix goals mill approved without an operator
// (flaky-fix-auto-approved events not yet looked at by this run) to a goal-limited run's
// scope when the task they fix belongs to a goal in that scope. A goal that fails CheckGoal
// is logged and skipped. A run limited to one task, or a run of every goal, takes none.
func (s *Scheduler) takeFlakyFixGoals(bg context.Context, st *runState) error {
	if st.scope == nil || st.o.Task != "" {
		return nil
	}
	evs, err := s.Store.Events(bg, st.flakySeq, 0)
	if err != nil {
		return fmt.Errorf("read the events to find auto-approved flaky-fix goals: %w; run `mill run %s` again", err, st.o.Goal)
	}
	for _, e := range evs {
		st.flakySeq = e.Seq
		if e.Kind != "flaky-fix-auto-approved" || e.GoalID == "" || st.scope[e.GoalID] {
			continue
		}
		var d store.FlakyFixAutoApprovedData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return fmt.Errorf("flaky-fix-auto-approved event %d: unreadable data: %w; run `mill run %s` again", e.Seq, err, st.o.Goal)
		}
		t, err := s.Store.GetTask(bg, d.ForTask)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("task %s: read it to place its flaky-fix goal %s: %w; run `mill run %s` again", d.ForTask, e.GoalID, err, st.o.Goal)
		}
		if t.GoalID == "" || !st.scope[t.GoalID] {
			continue
		}
		if err := s.checkGoal(bg, e.GoalID); err != nil {
			s.logf("goal %s: not taken into this run: %v", e.GoalID, err)
			continue
		}
		st.scope[e.GoalID] = true
		st.take(e.GoalID)
		s.logf("goal %s: flaky-fix draft approved automatically for %s; taken into this run", e.GoalID, d.ForTask)
	}
	return nil
}
