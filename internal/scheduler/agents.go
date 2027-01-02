package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/store"
)

// Notes of queued agent commands that do not start (store.SetQueuedWait).
const (
	agentNoJobNote    = "waiting for its task to be taken up again"
	agentLoadHoldNote = "waiting for load: a gate waits for the machine load, or another hold stops new agents"
)

// errRunEnded is what the desk is closed with when the run ends by itself.
var errRunEnded = errors.New("the run has ended")

// Free reports whether a slot is free, as TryTake would find it, without taking it.
func (s *AgentSlots) Free() bool {
	a := s.a
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.held < a.max
}

// agentStart is a queued agent command that only room in flight and a slot keep from starting.
type agentStart struct {
	cmd store.Command
	job agentcmd.Job
	// done is set when its task was done before this work on it (see doneWork).
	done bool
}

// startAgents is the executor of agent commands. Each poll it starts every queued one it can,
// each on its own goroutine under its own agent slot. A command needs a job waiting at the
// run's desk, a runner that may start agents, a job whose Check does not wait, no load hold,
// and room in flight unless its task or a keeper item on it already counts there. What keeps
// a command back is recorded as its note. Commands of dropped and landed tasks are skipped.
func (s *Scheduler) startAgents(ctx, bg context.Context, st *runState) error {
	st.agentsWaiting = false
	st.runnerHeld = map[string]bool{}
	cmds, err := s.Store.CommandQueue(bg)
	if err != nil {
		return fmt.Errorf("read the queued agent commands: %w; check that the mill database is readable", err)
	}
	var ready []agentStart
	skipped := map[string]bool{}
	loadAsked, loadHeld := false, false
	for _, c := range cmds {
		if c.Kind != store.CommandAgent || c.State != store.CommandQueued {
			continue
		}
		if _, ok := st.agents[c.ID]; ok {
			// Execute queued it again and its end is still on its way to st.done: the command
			// starts only after finishAgent, which would take the new run for the ended one.
			continue
		}
		t, err := s.Store.GetTask(bg, c.TaskID)
		if err != nil {
			return fmt.Errorf("read task %s of agent command %d: %w", c.TaskID, c.ID, err)
		}
		if t.Status == store.TaskDropped || t.Status == store.TaskLanded {
			if !skipped[t.ID] {
				skipped[t.ID] = true
				if err := s.skipAgents(bg, t); err != nil {
					return err
				}
			}
			continue
		}
		job, ok := st.desk.Job(c.ID)
		if !ok {
			if err := s.noteAgent(bg, c, agentNoJobNote); err != nil {
				return err
			}
			continue
		}
		_, running := st.running[c.TaskID]
		note := ""
		if !st.meetLimit {
			note = st.runnerHoldNote(job.Runner, running)
			st.runnerHeld[c.TaskID] = note != ""
		}
		if note == "" && job.Check != nil {
			wait, err := job.Check(ctx)
			if ctx.Err() != nil {
				return nil // the run ends: the command stays queued
			}
			note = wait
			if err != nil {
				note = fmt.Sprintf("cannot check whether it may start: %v", err)
				if c.Waiting != note {
					s.logf("%s: agent command %d: %s; asking again", c.TaskID, c.ID, note)
				}
			}
		}
		if note == "" {
			if !loadAsked {
				loadAsked, loadHeld = true, s.loadHeld(bg, &st.load)
			}
			if loadHeld {
				note = agentLoadHoldNote
			}
		}
		if note != "" {
			st.agentsWaiting = true
			if err := s.noteAgent(bg, c, note); err != nil {
				return err
			}
			continue
		}
		done, err := s.doneWork(bg, st, c.TaskID)
		if err != nil {
			return err
		}
		ready = append(ready, agentStart{cmd: c, job: job, done: done})
	}
	if ready, err = s.claimAgents(ctx, bg, st, ready); err != nil {
		return err
	}
	for _, r := range ready {
		st.agentsWaiting = true
		note := "" // a slot, or another command of its task: the store derives those
		if n, max := st.inFlight(), s.maxInFlight(); n >= max && !st.countsInFlight(r.cmd.TaskID) {
			note = store.InFlightFullWait(n, max)
		}
		if err := s.noteAgent(bg, r.cmd, note); err != nil {
			return err
		}
	}
	return nil
}

// claimAgents claims and starts commands of ready, in the order of the store's claim, while
// there are agent slots and room in flight, and returns those left queued. Attempts on
// work that was done before (agentStart.done) go first: the fixer sets a published task running,
// so by its status the store's claim cannot tell it from a new one.
func (s *Scheduler) claimAgents(ctx, bg context.Context, st *runState, ready []agentStart) ([]agentStart, error) {
	for {
		room := st.inFlight() < s.maxInFlight()
		var ids, first []int64
		for _, r := range ready {
			if room || st.countsInFlight(r.cmd.TaskID) {
				ids = append(ids, r.cmd.ID)
				if r.done {
					first = append(first, r.cmd.ID)
				}
			}
		}
		if len(ids) == 0 || !st.slots.tryTake() {
			return ready, nil
		}
		if ctx.Err() != nil {
			// The run ends, which may be what freed the slot: the commands stay queued.
			st.slots.untake()
			return ready, nil
		}
		var cmd store.Command
		var ok bool
		var err error
		for _, ids := range [][]int64{first, ids} {
			if len(ids) == 0 {
				continue
			}
			cmd, ok, err = s.Store.ClaimCommandPending(bg, st.agentClaimer, s.now(),
				store.ClaimFilter{Kinds: []string{store.CommandAgent}, IDs: ids})
			if err != nil || ok {
				break
			}
		}
		if err != nil || !ok {
			st.slots.untake()
			if err != nil {
				return ready, fmt.Errorf("claim an agent command: %w", err)
			}
			return ready, nil
		}
		i := slices.IndexFunc(ready, func(r agentStart) bool { return r.cmd.ID == cmd.ID })
		runner := ready[i].job.Runner
		ready = slices.Delete(ready, i, i+1)
		if err := s.startAgent(ctx, bg, st, cmd, runner); err != nil {
			return ready, err
		}
	}
}

// startAgent runs the claimed command cmd, whose agent uses the named runner and for which an
// agent slot is taken, in a goroutine that gives the slot back and ends on st.done. A
// command-started event is appended first; when that fails the command is queued again and the
// slot given back.
func (s *Scheduler) startAgent(ctx, bg context.Context, st *runState, cmd store.Command, runner string) error {
	if _, err := s.Store.AppendEvent(bg, "command-started", "", cmd.TaskID, map[string]string{
		"kind": cmd.Kind, "key": cmd.Key, "task": cmd.TaskID, "holder": cmd.Holder,
	}); err != nil {
		st.slots.untake()
		err = fmt.Errorf("record the start of agent command %d on %s: %w", cmd.ID, cmd.TaskID, err)
		if rerr := s.Store.RequeueCommand(bg, cmd.ID); rerr != nil {
			err = errors.Join(err, rerr)
		}
		return err
	}
	st.agents[cmd.ID] = cmd
	release := func() {} // a running task holds the assertion for its attempts
	if _, ok := st.running[cmd.TaskID]; !ok {
		release = s.holdAwake(st.o.Options, cmd.TaskID+": "+cmd.Key)
	}
	go func() {
		err := st.desk.Execute(ctx, agentcmd.Deps{Store: s.Store, Now: s.now}, cmd)
		release()
		paused := st.desk.Paused(runner)
		if paused {
			// Before the slot is free, so the run starts no task or move in its place.
			st.paused.Store(runner, true)
		}
		st.slots.release()
		st.done <- finished{agent: &cmd, agentRunner: runner, agentPaused: paused, err: err}
	}()
	return nil
}

// finishAgent forgets agent command cmd, whose Execute returned runErr, and appends its
// command-ended event. Execute has recorded its end and told the pipeline that waits for it;
// one it queued again has not ended. One it could not end fails the run.
func (s *Scheduler) finishAgent(bg context.Context, st *runState, cmd store.Command, runErr error) error {
	delete(st.agents, cmd.ID)
	cur, err := s.Store.CommandByID(bg, cmd.ID)
	if err != nil {
		return errors.Join(fmt.Errorf("read how agent command %d ended: %w", cmd.ID, err), runErr)
	}
	switch cur.State {
	case store.CommandQueued:
		return nil
	case store.CommandRunning:
		return fmt.Errorf("agent command %d on %s was not ended: %w", cmd.ID, cmd.TaskID, runErr)
	}
	return s.agentEnded(bg, cur)
}

// agentEnded appends the command-ended event of agent command c.
func (s *Scheduler) agentEnded(bg context.Context, c store.Command) error {
	if _, err := s.Store.AppendEvent(bg, "command-ended", "", c.TaskID, map[string]string{
		"kind": c.Kind, "key": c.Key, "task": c.TaskID, "status": c.State, "outcome": c.Outcome, "result_ref": c.ResultRef,
	}); err != nil {
		return fmt.Errorf("record the end of agent command %d on %s: %w", c.ID, c.TaskID, err)
	}
	return nil
}

// skipAgents skips the queued agent commands of t, which is dropped or landed.
func (s *Scheduler) skipAgents(bg context.Context, t store.Task) error {
	reason := "its task is " + t.Status
	n, err := s.Store.SkipQueuedAgents(bg, t.ID, 0, reason, s.now())
	if err != nil {
		return err
	}
	if n > 0 {
		s.logf("%s: queued agent command skipped: %s", t.ID, reason)
	}
	return nil
}

// noteAgent records note as what queued agent command c waits on, when it changed.
func (s *Scheduler) noteAgent(bg context.Context, c store.Command, note string) error {
	if c.Waiting == note {
		return nil
	}
	return s.Store.SetQueuedWait(bg, c.ID, note)
}

// countsInFlight reports whether taskID takes a unit of max_in_flight already, as a running
// task that does not wait for a gate or for load, or through a keeper item on it.
func (st *runState) countsInFlight(taskID string) bool {
	if _, ok := st.running[taskID]; ok && !st.gateWaiting[taskID] {
		return true
	}
	for _, w := range st.keeper {
		if w.TaskID == taskID && !st.ownGate(w) {
			return true
		}
	}
	return false
}

// doneWork reports whether taskID was done before the attempt it now has queued: a ci-fix or
// retry-held command on it runs, or its branch is published, as it stays once its CI failure
// sent the task back.
func (s *Scheduler) doneWork(bg context.Context, st *runState, taskID string) (bool, error) {
	for _, w := range st.keeper {
		if w.TaskID == taskID && w.Kind != store.CommandGate {
			return true, nil
		}
	}
	br, err := s.Store.GetBranch(bg, taskID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("order the attempt of %s in the queue: read its branch: %w; check that the mill database is readable", taskID, err)
	}
	return br.PublishedSHA != "", nil
}

// runnerHoldNote says why no agent of the named runner ("" when unknown) may start: runners
// logged out, limited or paused. It is "" when one may. A limit does not hold the attempt of a
// running task: the run waits for the reset, or ends, only once no task runs, so that attempt
// starts, meets the limit itself and ends its task rate limited.
func (st *runState) runnerHoldNote(name string, running bool) string {
	holds := func(held string) bool { return name == "" || held == "" || held == name }
	var why []string
	if names := slices.DeleteFunc(st.authRunners(), func(n string) bool { return !holds(n) }); len(names) > 0 {
		why = append(why, runnerNames(names)+" logged out")
	}
	if names := slices.DeleteFunc(st.limitedRunners(), func(n string) bool { return !holds(n) }); len(names) > 0 && !running {
		why = append(why, runnerNames(names)+" rate limited")
	}
	if len(why) == 0 && st.pausedRunner(name) {
		why = append(why, runnerNames([]string{name})+" paused: it starts no more agents")
	}
	if len(why) == 0 {
		return ""
	}
	return "waiting for its runner: " + strings.Join(why, "; ")
}
