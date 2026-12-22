package scheduler

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/msidorkevich/mill/internal/store"
)

// Wait and status reasons of the unreachable hold.
const (
	// WaitReachable is the wait reason of a ready pending task while the run is held because
	// the API or origin cannot be reached.
	WaitReachable = "waiting for the API and origin to be reachable"
	// ReasonReachable is the reason a task blocked as unreachable is set back to pending with
	// once the API and origin can be reached again.
	ReasonReachable = "API and origin reachable again"
)

// unreachHold is where a run stands after a task could not reach the API or origin: no task
// and no keeper work starts until Options.Reach reports them reachable again.
type unreachHold struct {
	// ids are the tasks that ended unreachable during the hold; reasons the block reasons they
	// ended with: after the hold a task goes back to pending only while it still has it.
	ids     []string
	reasons map[string]string
	// probe is set when Options.Reach is set: the hold ends once Reach returns nil. Without it
	// the run ends once running tasks finish, as after a usage limit without --wait-on-limit.
	probe bool
	// recorded is set once the hold is in the store (Store.SetRunHold).
	recorded bool
}

// holdUnreachable puts the run on hold after task id ended unreachable with reason: logged
// and recorded in the store when the hold begins, the task added to it either way.
func (s *Scheduler) holdUnreachable(bg context.Context, st *runState, id, reason string) error {
	if h := st.unreach; h != nil {
		if !slices.Contains(h.ids, id) {
			h.ids = append(h.ids, id)
		}
		h.reasons[id] = reason
		return nil
	}
	h := &unreachHold{ids: []string{id}, reasons: map[string]string{id: reason}, probe: st.o.Reach != nil}
	st.unreach = h
	if !h.probe {
		s.logf("API or origin unreachable: %s; starting no more agents, waiting for running tasks to finish", reason)
		return nil
	}
	s.logf("API or origin unreachable: %s; starting no agents, keeper work or publishes until it can be reached", reason)
	err := s.Store.SetRunHold(bg, st.o.RepoDir, store.RunHold{Kind: store.RunHoldUnreachable, What: reason, Since: s.now(), PID: os.Getpid()})
	if err != nil {
		return err
	}
	h.recorded = true
	return nil
}

// probing reports whether the run is held until Options.Reach reports the API and origin
// reachable.
func (st *runState) probing() bool { return st.unreach != nil && st.unreach.probe }

// heldUnreachable reports whether the task ended unreachable during the current hold.
func (st *runState) heldUnreachable(id string) bool {
	return st.unreach != nil && slices.Contains(st.unreach.ids, id)
}

// probeReach asks Options.Reach whether the API and origin can be reached and, when they can,
// ends the hold: the hold is cleared in the store, each task still blocked with the reason it
// ended with goes back to pending, the wait reasons of the hold are cleared and
// Options.OnReachable is called. A Reach error keeps the hold.
func (s *Scheduler) probeReach(ctx, bg context.Context, st *runState) error {
	if !st.probing() || ctx.Err() != nil {
		return nil
	}
	if err := st.o.Reach(ctx); err != nil {
		return nil
	}
	h := st.unreach
	if err := s.Store.ClearRunHold(bg, st.o.RepoDir); err != nil {
		return err
	}
	h.recorded = false
	st.unreach = nil
	for _, id := range h.ids {
		t, err := s.Store.GetTask(bg, id)
		if err != nil {
			return fmt.Errorf("read %s after the API and origin became reachable: %w", id, err)
		}
		if why := h.reasons[id]; t.Status != store.TaskBlocked || (why != "" && t.Reason != why) {
			s.logf("%s: not resumed after the API and origin became reachable: it is %s now", id, t.Status)
			continue
		}
		if err := s.Store.SetTaskStatus(bg, id, store.TaskPending, "", ReasonReachable); err != nil {
			return err
		}
		s.logf("%s: back to pending (%s)", id, ReasonReachable)
	}
	for _, id := range slices.Sorted(maps.Keys(st.waits)) {
		if st.waits[id] != WaitReachable {
			continue
		}
		if err := s.Store.SetWaitReason(bg, id, ""); err != nil {
			return err
		}
		delete(st.waits, id)
	}
	if st.o.OnReachable != nil {
		if err := st.o.OnReachable(ctx); err != nil {
			return fmt.Errorf("resume after the API and origin became reachable: %w", err)
		}
	}
	s.logf("API and origin reachable again; resuming")
	return nil
}

// endUnreachHold clears the hold from the store when the run ends while held.
func (s *Scheduler) endUnreachHold(bg context.Context, st *runState) error {
	if st.unreach == nil || !st.unreach.recorded {
		return nil
	}
	if err := s.Store.ClearRunHold(bg, st.o.RepoDir); err != nil {
		return err
	}
	st.unreach.recorded = false
	return nil
}

// goalHeldUnreachable reports whether the goal has a task that ended unreachable or with a
// host failure during a hold, or a pending task that may start once the hold ends.
func (s *Scheduler) goalHeldUnreachable(bg context.Context, st *runState, goalID string) (bool, error) {
	tasks, err := s.Store.GoalTasks(bg, goalID)
	if err != nil {
		return false, err
	}
	for _, t := range tasks {
		if st.selected(t) && (st.heldUnreachable(t.ID) || st.heldHost(t.ID) || (t.Status == store.TaskPending && !st.stuck[t.ID])) {
			return true, nil
		}
	}
	return false, nil
}
