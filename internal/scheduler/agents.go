package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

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

// agentStart is a queued agent command that only a slot keeps from starting.
type agentStart struct {
	StartableAgent
	// done is set when its task was done before this work on it (see doneWork).
	done bool
}

// AgentQueue is the queue of agent commands as the executor that starts them sees it.
type AgentQueue struct {
	Store *store.Store
	Desk  *agentcmd.Desk // where the jobs of the commands wait
	Now   func() time.Time
	Logf  func(format string, a ...any)
	// LoadHeld reports whether a hold on new agents, such as a gate that waits for the machine
	// load, keeps every command back. It is asked at most once, and only when it matters.
	LoadHeld func(ctx context.Context) bool
	// RunnerHold, when set, says why the runner of a job may not start an agent for the command
	// now, "" when it may. Nil holds none.
	RunnerHold func(c store.Command, job agentcmd.Job) string
	// Running, when set, reports whether the executor still has command id from an earlier start.
	Running func(id int64) bool
}

// StartableAgent is a queued agent command that may start once it has a slot.
type StartableAgent struct {
	Cmd store.Command
	Job agentcmd.Job
}

// StartableAgents returns the queued agent commands that may start: those with a job waiting at
// the desk, a runner that may start agents, a job whose Check does not wait, and no load hold.
// What keeps a command back is recorded as its note; waiting is set when that is so for one with
// a job at the desk. Commands of dropped and landed tasks are skipped. When ctx ends, none may
// start. Store reads and writes are made under ctx without its end.
func StartableAgents(ctx context.Context, q AgentQueue) (ready []StartableAgent, waiting bool, err error) {
	bg := context.WithoutCancel(ctx)
	cmds, err := q.Store.CommandQueue(bg)
	if err != nil {
		return nil, false, fmt.Errorf("read the queued agent commands: %w; check that the mill database is readable", err)
	}
	skipped := map[string]bool{}
	loadAsked, loadHeld := false, false
	for _, c := range cmds {
		if c.Kind != store.CommandAgent || c.State != store.CommandQueued {
			continue
		}
		if q.Running != nil && q.Running(c.ID) {
			// Execute queued it again and the executor has not handled that end yet: a new run
			// started now would be taken for the ended one.
			continue
		}
		t, err := q.Store.GetTask(bg, c.TaskID)
		if err != nil {
			return nil, waiting, fmt.Errorf("read task %s of agent command %d: %w", c.TaskID, c.ID, err)
		}
		if t.Status == store.TaskDropped || t.Status == store.TaskLanded {
			if !skipped[t.ID] {
				skipped[t.ID] = true
				if err := q.skip(bg, t); err != nil {
					return nil, waiting, err
				}
			}
			continue
		}
		job, ok := q.Desk.Job(c.ID)
		if !ok {
			if err := noteAgent(bg, q.Store, c, agentNoJobNote); err != nil {
				return nil, waiting, err
			}
			continue
		}
		note := ""
		if q.RunnerHold != nil {
			note = q.RunnerHold(c, job)
		}
		if note == "" && job.Check != nil {
			wait, err := job.Check(ctx)
			if ctx.Err() != nil {
				return nil, waiting, nil // the executor ends: the command stays queued
			}
			note = wait
			if err != nil {
				note = fmt.Sprintf("cannot check whether it may start: %v", err)
				if c.Waiting != note {
					q.Logf("%s: agent command %d: %s; asking again", c.TaskID, c.ID, note)
				}
			}
		}
		if note == "" {
			if !loadAsked {
				loadAsked, loadHeld = true, q.LoadHeld(bg)
			}
			if loadHeld {
				note = agentLoadHoldNote
			}
		}
		if note != "" {
			waiting = true
			if err := noteAgent(bg, q.Store, c, note); err != nil {
				return nil, waiting, err
			}
			continue
		}
		ready = append(ready, StartableAgent{Cmd: c, Job: job})
	}
	return ready, waiting, nil
}

// startAgents is the executor of agent commands. Each poll it starts every queued one it can
// (StartableAgents), each on its own goroutine under its own agent slot. What keeps a command
// back is recorded as its note. None needs room in flight: its task or a keeper item on it
// counts there already, or a keeper pass waits for it, which a full run must not hold up, as no
// other pass runs meanwhile.
func (s *Scheduler) startAgents(ctx, bg context.Context, st *runState) error {
	st.runnerHeld = map[string]bool{}
	startable, waiting, err := StartableAgents(ctx, AgentQueue{Store: s.Store, Desk: st.desk, Now: s.now, Logf: s.logf,
		LoadHeld: func(ctx context.Context) bool { return s.loadHeld(ctx, &st.load) },
		RunnerHold: func(c store.Command, job agentcmd.Job) string {
			if st.meetLimit {
				return ""
			}
			_, running := st.running[c.TaskID]
			note := st.runnerHoldNote(job.Runner, running)
			st.runnerHeld[c.TaskID] = note != ""
			return note
		},
		Running: func(id int64) bool {
			_, ok := st.agents[id]
			return ok
		}})
	st.agentsWaiting = waiting
	if err != nil {
		return err
	}
	var ready []agentStart
	for _, a := range startable {
		done, err := s.doneWork(bg, st, a.Cmd.TaskID)
		if err != nil {
			return err
		}
		ready = append(ready, agentStart{StartableAgent: a, done: done})
	}
	if ready, err = s.claimAgents(ctx, bg, st, ready); err != nil {
		return err
	}
	for _, r := range ready {
		st.agentsWaiting = true
		// A slot, or another command of its task: the store derives those.
		if err := noteAgent(bg, s.Store, r.Cmd, ""); err != nil {
			return err
		}
	}
	return nil
}

// claimAgents claims and starts commands of ready, in the order of the store's claim, while
// there are agent slots, and returns those left queued. Attempts on
// work that was done before (agentStart.done) go first: the fixer sets a published task running,
// so by its status the store's claim cannot tell it from a new one.
func (s *Scheduler) claimAgents(ctx, bg context.Context, st *runState, ready []agentStart) ([]agentStart, error) {
	for {
		var ids, first []int64
		for _, r := range ready {
			ids = append(ids, r.Cmd.ID)
			if r.done {
				first = append(first, r.Cmd.ID)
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
		i := slices.IndexFunc(ready, func(r agentStart) bool { return r.Cmd.ID == cmd.ID })
		runner := ready[i].Job.Runner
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

// skip skips the queued agent commands of t, which is dropped or landed.
func (q AgentQueue) skip(ctx context.Context, t store.Task) error {
	reason := "its task is " + t.Status
	n, err := q.Store.SkipQueuedAgents(ctx, t.ID, 0, reason, q.Now())
	if err != nil {
		return err
	}
	if n > 0 {
		q.Logf("%s: queued agent command skipped: %s", t.ID, reason)
	}
	return nil
}

// noteAgent records note as what queued agent command c waits on, when it changed.
func noteAgent(ctx context.Context, s *store.Store, c store.Command, note string) error {
	if c.Waiting == note {
		return nil
	}
	return s.SetQueuedWait(ctx, c.ID, note)
}

// awaitEnd waits for something active to end once nothing starts any more, because of why. A
// task or keeper item whose attempt is queued must not wait for it: the run's own desk is
// closed, and with a shared one (Scheduler.Desk) the context of that task or item ends, as the
// attempts others left there stay. ok is false when it has to look again: nothing ended yet.
func (s *Scheduler) awaitEnd(bg context.Context, st *runState, why error) (f finished, ok bool) {
	if s.Desk == nil {
		st.desk.Close(why)
		return <-st.done, true
	}
	cmds, err := s.Store.CommandQueue(bg)
	if err != nil {
		// Which ones wait is not known: one left waiting would hold the run forever.
		s.logf("the run ends: read the queued agent commands: %v; interrupting what runs", err)
		for _, cancel := range st.cancels {
			cancel()
		}
		for _, cancel := range st.keeperCancels {
			cancel()
		}
		return <-st.done, true
	}
	for _, c := range cmds {
		if _, waits := st.desk.Job(c.ID); !waits || c.Kind != store.CommandAgent {
			continue
		}
		if cancel, ok := st.cancels[c.TaskID]; ok {
			cancel()
		}
		for id, w := range st.keeper {
			if w.TaskID == c.TaskID && w.Kind != store.CommandGate {
				st.keeperCancels[id]()
			}
		}
	}
	return st.waitFull()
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
