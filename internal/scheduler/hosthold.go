package scheduler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"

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

// KeeperHost carries the host failures of keeper steps a run starts outside its scheduler
// (Options.KeeperHost) into the scheduler, and tells those steps whether the run is held on
// the host. It is safe for concurrent use.
type KeeperHost struct {
	mu      sync.Mutex
	pending []error
	held    bool
}

// Failed reports that a keeper step failed with err, a host failure (host.ErrHost): the
// scheduler's next loop pass handles it as a keeper work item's host failure.
func (k *KeeperHost) Failed(err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.pending = append(k.pending, err)
}

// Held reports whether the run is held because the host does not work: a keeper step starts
// no work then.
func (k *KeeperHost) Held() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.held
}

func (k *KeeperHost) take() []error {
	k.mu.Lock()
	defer k.mu.Unlock()
	errs := k.pending
	k.pending = nil
	return errs
}

func (k *KeeperHost) setHeld(held bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.held = held
}

// hostFailed handles task id ending with a host failure (pipeline.Outcome.HostFailed) and
// block reason; id "" is a keeper step that has no task. Without Options.HostCheck it does
// nothing. During a hold the task joins it. Otherwise HostCheck is called once: when it passes
// the task goes back to pending at once (no attempt is spent), while it still has its host
// block; when it fails the run is held.
func (s *Scheduler) hostFailed(bg context.Context, st *runState, id, reason string) error {
	if st.o.HostCheck == nil {
		return nil
	}
	if h := st.host; h != nil {
		if id == "" {
			return nil
		}
		if !slices.Contains(h.ids, id) {
			h.ids = append(h.ids, id)
		}
		h.reasons[id] = reason
		return nil
	}
	cerr := st.o.HostCheck(bg)
	if cerr == nil {
		if id == "" {
			return nil
		}
		return s.resumeHostBlocked(bg, id, reason)
	}
	st.host = &hostHold{reasons: map[string]string{}}
	if id != "" {
		st.host.ids = []string{id}
		st.host.reasons[id] = reason
	}
	if k := st.o.KeeperHost; k != nil {
		k.setHeld(true)
	}
	s.logf("host does not work: %v; starting no tasks until it works again", cerr)
	err := s.Store.SetRunHold(bg, st.o.RepoDir, store.RunHold{Kind: store.RunHoldHost, What: cerr.Error(), Since: s.now(), PID: os.Getpid()})
	if err != nil {
		return err
	}
	st.host.recorded = true
	return nil
}

// keeperHostFailed handles keeper work item w whose run failed with runErr, a host failure:
// the item is queued again, unstarted, so a later pass runs it again, and the host is checked
// as for a task's host failure (hostFailed). Its task is left as it is.
func (s *Scheduler) keeperHostFailed(bg context.Context, st *runState, w store.Command, runErr error) error {
	s.logf("%s: keeper %s failed on the host: %v; it is queued again", w.TaskID, w.Kind, runErr)
	if err := s.Store.RequeueCommand(bg, w.ID); err != nil {
		return errors.Join(err, s.endCommandSlots(st, w))
	}
	if err := s.endCommandSlots(st, w); err != nil {
		return err
	}
	return s.hostFailed(bg, st, "", "")
}

// takeKeeperHostFailures handles the host failures of the keeper steps run outside the
// scheduler (Options.KeeperHost) reported since the last loop pass.
func (s *Scheduler) takeKeeperHostFailures(bg context.Context, st *runState) error {
	k := st.o.KeeperHost
	if k == nil || st.o.HostCheck == nil {
		return nil
	}
	for _, err := range k.take() {
		s.logf("keeper step failed on the host: %v", err)
		if err := s.hostFailed(bg, st, "", ""); err != nil {
			return err
		}
	}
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
	if k := st.o.KeeperHost; k != nil {
		k.setHeld(false)
	}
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
	if st.host == nil {
		return nil
	}
	if k := st.o.KeeperHost; k != nil {
		k.setHeld(false)
	}
	if !st.host.recorded {
		return nil
	}
	if err := s.Store.ClearRunHold(bg, st.o.RepoDir); err != nil {
		return err
	}
	st.host.recorded = false
	return nil
}
