package cli

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/store"
)

// agentLoadHold reports whether new agents are held: below battery_min_level, or while a gate
// waits for the machine load, in this or another mill process (publish, keep).
func agentLoadHold(env Env, s *store.Store) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		if env.battery != nil && env.battery.held() {
			return true, nil
		}
		return s.GateWaitingForLoad(ctx)
	}
}

// drainAgents starts the queued agent commands whose jobs wait at desk, as drainGates runs the
// gate commands, until ctx ends or stop is called, while may allows it: no scheduler runs then.
// Each command runs on a goroutine of its own with one of slots, which it shares with the
// scheduler. It looks again when the desk has a new job or an attempt ended, and every
// env.SchedulerPoll (scheduler.DefaultPollInterval when unset). A failure to read or write the
// queue is printed and retried. resume is called as an attempt ends with its runner paused at
// desk; it ends the pause unless a scheduler runs by then, whose pause it may be.
// stop interrupts the attempts still running and waits for them.
func drainAgents(ctx context.Context, env Env, s *store.Store, desk *agentcmd.Desk, slots *scheduler.AgentSlots, may func() bool, resume func(runner string)) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	poll := env.SchedulerPoll
	if poll <= 0 {
		poll = scheduler.DefaultPollInterval
	}
	d := &agentDrain{env: env, s: s, desk: desk, slots: slots, resume: resume, claimer: store.NewClaimer("agent"),
		hold: agentLoadHold(env, s), ended: make(chan struct{}, 1)}
	go func() {
		defer close(done)
		defer d.attempts.Wait()
		t := time.NewTicker(poll)
		defer t.Stop()
		for ctx.Err() == nil {
			var wake <-chan struct{} // the scheduler's while it runs
			if may() {
				wake = desk.Wake()
				if err := d.start(ctx); err != nil && ctx.Err() == nil {
					fmt.Fprintf(env.Stderr, "mill run: %v; the agent command worker tries again\n", err)
				}
			}
			select {
			case <-ctx.Done():
			case <-t.C:
			case <-wake:
			case <-d.ended:
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// agentDrain is the worker of drainAgents.
type agentDrain struct {
	env      Env
	s        *store.Store
	desk     *agentcmd.Desk
	slots    *scheduler.AgentSlots
	resume   func(runner string)
	claimer  store.Claimer
	hold     func(context.Context) (bool, error)
	holdErr  string // the last error of hold, printed once while it repeats
	attempts sync.WaitGroup
	ended    chan struct{} // signalled when an attempt gave its slot back
}

// held asks hold; an error holds the start too.
func (d *agentDrain) held(ctx context.Context) bool {
	held, err := d.hold(ctx)
	if err == nil {
		d.holdErr = ""
		return held
	}
	if msg := err.Error(); msg != d.holdErr {
		d.holdErr = msg
		fmt.Fprintf(d.env.Stderr, "mill run: load hold: %v; starting no agent until it can be checked\n", err)
	}
	return true
}

// start starts the agent commands that may start while a slot is free, in the order of the
// store's claim.
func (d *agentDrain) start(ctx context.Context) error {
	ready, _, err := scheduler.StartableAgents(ctx, scheduler.AgentQueue{Store: d.s, Desk: d.desk, Now: d.env.now, LoadHeld: d.held,
		Logf: func(format string, a ...any) { fmt.Fprintf(d.env.Stdout, format+"\n", a...) }})
	if err != nil {
		return err
	}
	bg := context.WithoutCancel(ctx)
	jobs := map[int64]agentcmd.Job{}
	var ids []int64
	for _, r := range ready {
		jobs[r.Cmd.ID] = r.Job
		ids = append(ids, r.Cmd.ID)
		if r.Cmd.Waiting != "" {
			// Only a slot, or another command of its task, keeps it back now: the store derives those.
			if err := d.s.SetQueuedWait(bg, r.Cmd.ID, ""); err != nil {
				return err
			}
		}
	}
	for range ids {
		release, ok := d.slots.TryTake()
		if !ok {
			return nil
		}
		// A command claimed before is no longer queued, so the claim takes each once.
		cmd, ok, err := d.s.ClaimCommandPending(bg, d.claimer, d.env.now(), store.ClaimFilter{Kinds: []string{store.CommandAgent}, IDs: ids})
		if err != nil || !ok {
			release()
			if err != nil {
				return fmt.Errorf("claim an agent command: %w", err)
			}
			return nil
		}
		d.attempts.Add(1)
		go d.run(ctx, cmd, jobs[cmd.ID].Runner, release)
	}
	return nil
}

// run runs the claimed command cmd, whose agent uses the named runner, and gives its slot back.
// Execute tells the pipeline that waits for the attempt how it ended; only a command it could
// not end is reported here.
func (d *agentDrain) run(ctx context.Context, cmd store.Command, runner string, release func()) {
	defer d.attempts.Done()
	err := d.desk.Execute(ctx, agentcmd.Deps{Store: d.s, Now: d.env.now}, cmd)
	if d.desk.Paused(runner) {
		// Its login expired, which refused the attempts queued meanwhile. While no scheduler runs
		// that would end the run for it, the next attempt finds out whether the login works again.
		d.resume(runner)
	}
	release()
	select {
	case d.ended <- struct{}{}:
	default:
	}
	c, rerr := d.s.CommandByID(context.WithoutCancel(ctx), cmd.ID)
	if rerr != nil {
		err = errors.Join(err, rerr)
	}
	if rerr != nil || c.State == store.CommandRunning && c.Holder == d.claimer.Owner && err != nil {
		fmt.Fprintf(d.env.Stderr, "mill run: agent command %d on %s was not ended: %v; run `mill run` again to take it up\n", cmd.ID, cmd.TaskID, err)
	}
}
