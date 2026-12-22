package scheduler

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/msidorkevich/mill/internal/store"
)

// Wait and status reasons of the host hold.
const (
	// WaitHost is the wait reason of a ready pending task while the run is held because the
	// host workers run on does not work.
	WaitHost = "waiting for the host to work"
	// ReasonHostWorks is the reason a task blocked by a host failure is set back to pending
	// with once the host works.
	ReasonHostWorks = "host works again"
)

// hostHold is where a run stands after a task ended because the host did not work and
// Options.HostCheck failed: no task and no keeper work starts until HostCheck passes.
type hostHold struct {
	// ids are the tasks that ended with a host failure during the hold; reasons the block
	// reasons they ended with: after the hold a task goes back to pending only while it still
	// has it.
	ids     []string
	reasons map[string]string
	// recorded is set once the hold is in the store (Store.SetRunHold).
	recorded bool
}

// hostFailed handles task id ending with a host failure (pipeline.Outcome.HostFailed) and
// block reason. Without Options.HostCheck it does nothing. During a hold the task joins it.
// Otherwise HostCheck is called once: when it passes the task goes back to pending at once
// (no attempt is spent), while it still has its host block; when it fails the run is held.
func (s *Scheduler) hostFailed(bg context.Context, st *runState, id, reason string) error {
	if st.o.HostCheck == nil {
		return nil
	}
	if h := st.host; h != nil {
		if !slices.Contains(h.ids, id) {
			h.ids = append(h.ids, id)
		}
		h.reasons[id] = reason
		return nil
	}
	cerr := st.o.HostCheck(bg)
	if cerr == nil {
		return s.resumeHostBlocked(bg, id, reason)
	}
	st.host = &hostHold{ids: []string{id}, reasons: map[string]string{id: reason}}
	s.logf("host does not work: %v; starting no tasks until it works again", cerr)
	err := s.Store.SetRunHold(bg, st.o.RepoDir, store.RunHold{Kind: store.RunHoldHost, What: cerr.Error(), Since: s.now(), PID: os.Getpid()})
	if err != nil {
		return err
	}
	st.host.recorded = true
	return nil
}

// resumeHostBlocked sets task id back to pending when it is still blocked with the host
// reason it ended with.
func (s *Scheduler) resumeHostBlocked(bg context.Context, id, reason string) error {
	t, err := s.Store.GetTask(bg, id)
	if err != nil {
		return fmt.Errorf("read %s after the host worked: %w", id, err)
	}
	if t.Status != store.TaskBlocked || (reason != "" && t.Reason != reason) {
		s.logf("%s: not resumed after the host worked: it is %s now", id, t.Status)
		return nil
	}
	if err := s.Store.SetTaskStatus(bg, id, store.TaskPending, "", ReasonHostWorks); err != nil {
		return err
	}
	s.logf("%s: back to pending (%s)", id, ReasonHostWorks)
	return nil
}

// heldHost reports whether the task ended with a host failure during the current hold.
func (st *runState) heldHost(id string) bool {
	return st.host != nil && slices.Contains(st.host.ids, id)
}

// probeHost calls Options.HostCheck while the run is held on the host and, when it passes,
// ends the hold: the hold is cleared in the store, each task still blocked with the reason it
// ended with goes back to pending and the wait reasons of the hold are cleared. A failing
// check keeps the hold.
func (s *Scheduler) probeHost(ctx, bg context.Context, st *runState) error {
	if st.host == nil || ctx.Err() != nil {
		return nil
	}
	if err := st.o.HostCheck(ctx); err != nil {
		return nil
	}
	h := st.host
	if err := s.Store.ClearRunHold(bg, st.o.RepoDir); err != nil {
		return err
	}
	h.recorded = false
	st.host = nil
	for _, id := range h.ids {
		if err := s.resumeHostBlocked(bg, id, h.reasons[id]); err != nil {
			return err
		}
	}
	for _, id := range slices.Sorted(maps.Keys(st.waits)) {
		if st.waits[id] != WaitHost {
			continue
		}
		if err := s.Store.SetWaitReason(bg, id, ""); err != nil {
			return err
		}
		delete(st.waits, id)
	}
	s.logf("host works again; resuming")
	return nil
}

// endHostHold clears the hold from the store when the run ends while held.
func (s *Scheduler) endHostHold(bg context.Context, st *runState) error {
	if st.host == nil || !st.host.recorded {
		return nil
	}
	if err := s.Store.ClearRunHold(bg, st.o.RepoDir); err != nil {
		return err
	}
	st.host.recorded = false
	return nil
}
