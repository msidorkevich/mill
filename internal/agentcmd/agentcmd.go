// Package agentcmd is the agent command: it queues one attempt of a task's agent and runs it in
// the process that waits for it, at once or when the executor of its Desk starts it. It
// decides nothing that follows a result.
package agentcmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// DefaultPoll is how often Run asks again in production whether its attempt may start.
const DefaultPoll = 500 * time.Millisecond

// Interrupted is the outcome of a command whose context ended while its attempt ran.
const Interrupted = "interrupted"

// superseded is the outcome of a queued attempt skipped for another one of its task.
const superseded = "superseded"

var (
	// ErrNotReady is returned by Job.Run when it started nothing because Check's answer no
	// longer holds: the command is queued again and Check is asked again.
	ErrNotReady = errors.New("the attempt may not start yet")
	// ErrPaused says that the attempt's runner starts no more agents.
	ErrPaused = errors.New("the runner starts no more agents")
)

// Input is the attempt an agent command runs, stored as the command's input.
type Input struct {
	Task    string `json:"task"`
	Attempt int    `json:"attempt"`
	Role    string `json:"role"`
}

// ParseInput reads the input of the agent command c.
func ParseInput(c store.Command) (Input, error) {
	if c.Kind != store.CommandAgent {
		return Input{}, fmt.Errorf("read the input of command %d: it is a %s command, not a %s command", c.ID, c.Kind, store.CommandAgent)
	}
	var in Input
	if err := json.Unmarshal(c.Input, &in); err != nil {
		return Input{}, fmt.Errorf("read the input of agent command %d: %w; queue the attempt again", c.ID, err)
	}
	if in.Task == "" || in.Role == "" {
		return Input{}, fmt.Errorf("read the input of agent command %d: it has no task or role; queue the attempt again", c.ID)
	}
	return in, nil
}

// Key is the command key of in: one command of an attempt and role is queued or running at a
// time.
func Key(in Input) string {
	return fmt.Sprintf("agent %s a%d %s", in.Task, in.Attempt, in.Role)
}

// End is how the command of an attempt ends.
type End struct {
	State     string // store.CommandDone or store.CommandFailed
	Outcome   string
	ResultRef string // the path under .mill/runs of what the attempt produced, "" when none
	// PauseRunner names the runner whose login expired, "" when none.
	PauseRunner string
}

// Job is the work of an agent command.
type Job struct {
	Runner string // the runner the attempt's agent uses
	// Check returns what the attempt still waits on, "" when it may start. A nil Check never
	// waits.
	Check func(ctx context.Context) (wait string, err error)
	// Run runs the attempt. It returns ErrNotReady, having started nothing, when Check's answer
	// no longer holds.
	Run func(ctx context.Context) (End, error)
}

// Deps is what Run needs.
type Deps struct {
	Store *store.Store
	Now   func() time.Time // defaults to time.Now
	// Poll is how often Check and the queue are read while the command waits; 0 means
	// DefaultPoll.
	Poll time.Duration
}

func (d Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// Run queues the attempt in as an agent command, waits until it may start, runs job in this
// process and ends the command with job's End. Other queued attempts of the task are skipped as
// superseded first, and a queued command of the same key is joined instead of adding one. So is
// one a dead process claimed but never started; one it started ends as interrupted, and a new
// command is queued.
//
// An error of job.Run ends the command failed and is returned; ErrNotReady puts it back in the
// queue instead. When ctx ends before the attempt starts, or Check fails, the command stays
// queued for the next Run of the attempt and the error is returned. When ctx ends during
// job.Run, the command ends failed with the outcome Interrupted and ctx's error is returned.
//
// Under a ctx with a Desk, Run does not claim the command: it leaves job at the desk and waits
// until the executor has run it, ctx ends or the desk is closed. It returns ErrPaused, and the
// command is skipped, when job's runner is paused before the attempt starts.
func Run(ctx context.Context, d Deps, in Input, priority int, reason string, job Job) error {
	if job.Run == nil {
		return fmt.Errorf("run %s: the job has no Run; pass the function that runs the attempt", Key(in))
	}
	id, err := queue(ctx, d, in, priority, reason)
	if err != nil {
		return err
	}
	if desk := DeskFrom(ctx); desk != nil {
		if err := desk.wait(ctx, d, id, job); err != nil {
			return fmt.Errorf("run %s: %w", Key(in), err)
		}
		return nil
	}
	poll := d.Poll
	if poll <= 0 {
		poll = DefaultPoll
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	claimer := store.NewClaimer("agent")
	for {
		cmd, ok, err := claimReady(ctx, d, claimer, id, job)
		if err != nil {
			return fmt.Errorf("run %s: %w", Key(in), err)
		}
		if ok {
			if _, err := runClaimed(ctx, d, cmd, job); !errors.Is(err, ErrNotReady) {
				return err
			}
		}
		select {
		case <-t.C:
		case <-ctx.Done():
			return fmt.Errorf("run %s: agent command %d is still queued: %w", Key(in), id, ctx.Err())
		}
	}
}

// queue skips the other queued agent commands of in's task and queues in, or joins the active
// command of its key that the store keeps, and returns the command's id.
func queue(ctx context.Context, d Deps, in Input, priority int, reason string) (int64, error) {
	if in.Task == "" || in.Role == "" {
		return 0, fmt.Errorf("queue %s: the task and the role are required; pass both", Key(in))
	}
	input, err := json.Marshal(in)
	if err != nil {
		return 0, fmt.Errorf("queue %s: encode the input: %w", Key(in), err)
	}
	cmds, err := d.Store.CommandQueue(ctx)
	if err != nil {
		return 0, fmt.Errorf("queue %s: %w", Key(in), err)
	}
	var same int64 // the command of the key already in the queue
	for _, c := range cmds {
		if c.Kind == store.CommandAgent && c.Key == Key(in) {
			same = c.ID
		}
	}
	if _, err := d.Store.SkipQueuedAgents(ctx, in.Task, same, superseded, d.now()); err != nil {
		return 0, fmt.Errorf("queue %s: %w", Key(in), err)
	}
	id, _, err := d.Store.QueueCommand(ctx, store.QueueSpec{
		Kind: store.CommandAgent, TaskID: in.Task, Key: Key(in), Input: input, Priority: priority, Reason: reason,
	}, d.now())
	return id, err
}

// endedElsewhere is the error of a Run whose command c ended before its attempt started.
func endedElsewhere(c store.Command) error {
	return fmt.Errorf("agent command %d ended %s before it started here (%s); run the attempt again if it is still wanted", c.ID, c.State, c.Outcome)
}

// claimReady claims the command id for c when job's Check lets it start; ok is false when it
// has to wait. A command that ended, or that another live process runs, is an error: this
// process can no longer run it.
func claimReady(ctx context.Context, d Deps, c store.Claimer, id int64, job Job) (cmd store.Command, ok bool, err error) {
	cur, err := d.Store.CommandByID(ctx, id)
	if err != nil {
		return store.Command{}, false, err
	}
	switch cur.State {
	case store.CommandQueued, store.CommandRunning: // the claim settles those of dead processes
	default:
		return store.Command{}, false, endedElsewhere(cur)
	}
	if job.Check != nil {
		wait, err := job.Check(ctx)
		if err != nil {
			return store.Command{}, false, fmt.Errorf("check whether agent command %d may start: %w", id, err)
		}
		if wait != "" {
			return store.Command{}, false, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return store.Command{}, false, fmt.Errorf("agent command %d is still queued: %w", id, err)
	}
	// Not under ctx: a claim cut short could leave it unknown whether the command was taken.
	sctx := context.WithoutCancel(ctx)
	cmd, ok, err = d.Store.ClaimCommandPending(sctx, c, d.now(), store.ClaimFilter{Kinds: []string{store.CommandAgent}, IDs: []int64{id}})
	if err != nil || ok {
		return cmd, ok, err
	}
	if cur, err = d.Store.CommandByID(sctx, id); err != nil {
		return store.Command{}, false, err
	}
	if cur.State == store.CommandRunning {
		return store.Command{}, false, fmt.Errorf("agent command %d is already run by %s; wait until it ends, then run the attempt again", id, cur.Holder)
	}
	return store.Command{}, false, nil
}

// runClaimed starts the claimed command cmd for its holder, runs job and ends the command with
// the End it returns. The command is queued again, unstarted, when ctx ended before the start
// (ctx's error is returned) and when job.Run returns ErrNotReady (which is returned). It ends
// failed on any other error of job.Run, which is returned, and as Interrupted when ctx ended
// during job.Run. The store writes do not depend on ctx.
func runClaimed(ctx context.Context, d Deps, cmd store.Command, job Job) (End, error) {
	sctx := context.WithoutCancel(ctx)
	requeue := func(why error) (End, error) {
		if err := d.Store.RequeueCommand(sctx, cmd.ID); err != nil {
			// Not why itself: the command is not queued, so an ErrNotReady must not look like it.
			return End{}, fmt.Errorf("run agent command %d: put it back in the queue (%v): %w", cmd.ID, why, err)
		}
		return End{}, fmt.Errorf("run agent command %d: it is queued again: %w", cmd.ID, why)
	}
	if err := ctx.Err(); err != nil {
		return requeue(err)
	}
	if err := d.Store.StartCommand(sctx, cmd.ID, cmd.Holder, d.now()); err != nil {
		return requeue(err)
	}
	end, err := job.Run(ctx)
	if errors.Is(err, ErrNotReady) {
		return requeue(err)
	}
	switch {
	case ctx.Err() != nil:
		end.State, end.Outcome = store.CommandFailed, Interrupted
		if !errors.Is(err, ctx.Err()) {
			err = errors.Join(ctx.Err(), err)
		}
	case err != nil:
		end.State, end.Outcome = store.CommandFailed, err.Error()
	case end.State != store.CommandDone && end.State != store.CommandFailed:
		err = fmt.Errorf("the attempt ended with state %q, not %q or %q; return one of them from Job.Run", end.State, store.CommandDone, store.CommandFailed)
		end.State, end.Outcome = store.CommandFailed, err.Error()
	}
	if ferr := d.Store.FinishCommand(sctx, cmd.ID, end.State, end.Outcome, end.ResultRef, d.now()); ferr != nil {
		err = errors.Join(err, ferr)
	}
	if err != nil {
		return end, fmt.Errorf("run agent command %d: %w", cmd.ID, err)
	}
	return end, nil
}
