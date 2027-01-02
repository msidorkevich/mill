package agentcmd

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// Desk connects the pipelines of a process, which wait for their attempts, with the executor
// that starts them. Run under a context with a Desk leaves its Job at the desk; the executor
// claims the command of a job that may start and passes it to Execute.
type Desk struct {
	wake chan struct{}

	mu      sync.Mutex
	waiters map[int64]*waiter // by command id
	paused  map[string]bool   // by runner, "" for every runner
	closed  error             // what Close was called with, nil while the desk is open
}

// States of a waiter.
const (
	waiterQueued  = iota // its attempt has not started
	waiterRunning        // Execute has its command
	waiterSettled        // err says how its wait ended
)

// waiter is a Run that waits for its attempt. Desk.mu guards state, and err until done is
// closed. One refused by a pause stays at the desk, settled, until its command is skipped.
type waiter struct {
	ctx   context.Context
	job   Job
	state int
	err   error
	done  chan struct{} // closed when the waiter is settled
}

func (w *waiter) settle(err error) {
	w.state, w.err = waiterSettled, err
	close(w.done)
}

// NewDesk returns an open desk without waiters.
func NewDesk() *Desk {
	return &Desk{wake: make(chan struct{}, 1), waiters: map[int64]*waiter{}, paused: map[string]bool{}}
}

type deskKey struct{}

// WithDesk returns ctx with k as the desk Run leaves its jobs at; nil takes the desk out.
func WithDesk(ctx context.Context, k *Desk) context.Context {
	return context.WithValue(ctx, deskKey{}, k)
}

// DeskFrom returns the desk of ctx, nil when it has none.
func DeskFrom(ctx context.Context) *Desk {
	k, _ := ctx.Value(deskKey{}).(*Desk)
	return k
}

// Job returns the job that waits for the queued command id; ok is false when none does, and
// the executor must not start the command then.
func (k *Desk) Job(id int64) (job Job, ok bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	w := k.waiters[id]
	if w == nil || w.state != waiterQueued {
		return Job{}, false
	}
	return w.job, true
}

// Wake returns the channel that is signalled when a job is registered or an attempt ends.
func (k *Desk) Wake() <-chan struct{} { return k.wake }

func (k *Desk) signal() {
	select {
	case k.wake <- struct{}{}:
	default: // a signal is already pending
	}
}

// Pause lets runner ("" for every runner) start no more agents: its waiters whose attempt has
// not started return ErrPaused, now and when they register later, and their commands are
// skipped. Attempts already running go on.
func (k *Desk) Pause(runner string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.paused[runner] = true
	for _, w := range k.waiters {
		if w.state == waiterQueued && k.isPaused(w.job.Runner) {
			w.settle(pausedError(w.job.Runner))
		}
	}
}

// Resume lets runner start agents again; "" ends every pause. A pause of every runner is ended
// only by "".
func (k *Desk) Resume(runner string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if runner == "" {
		clear(k.paused)
		return
	}
	delete(k.paused, runner)
}

// Paused reports whether runner is paused, by itself or with every runner.
func (k *Desk) Paused(runner string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.isPaused(runner)
}

// isPaused is Paused for a caller that holds k.mu.
func (k *Desk) isPaused(runner string) bool { return k.paused[""] || k.paused[runner] }

func pausedError(runner string) error {
	return fmt.Errorf("runner %q is paused: %w", runner, ErrPaused)
}

// Close says that the executor has ended with err. Waiters whose attempt has not started, and
// those that register later, return an error that wraps err; their commands stay queued.
func (k *Desk) Close(err error) {
	if err == nil {
		err = errors.New("it was stopped")
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed != nil {
		return
	}
	k.closed = err
	for id, w := range k.waiters {
		if w.state == waiterQueued {
			k.refuse(id, w)
		}
	}
}

// refuse settles the queued waiter w of command id when its attempt can no longer start: its
// runner is paused, the desk is closed or its context ended. The caller holds k.mu.
func (k *Desk) refuse(id int64, w *waiter) {
	switch {
	case k.isPaused(w.job.Runner):
		w.settle(pausedError(w.job.Runner)) // stays at the desk until its command is skipped
	case k.closed != nil:
		delete(k.waiters, id)
		w.settle(fmt.Errorf("agent command %d is still queued: the executor of agent commands has ended: %w", id, k.closed))
	case w.ctx.Err() != nil:
		delete(k.waiters, id)
		w.settle(fmt.Errorf("agent command %d is still queued: %w", id, w.ctx.Err()))
	}
}

// register leaves job at the desk for the command id.
func (k *Desk) register(ctx context.Context, id int64, job Job) (*waiter, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if w := k.waiters[id]; w != nil && w.state != waiterSettled {
		return nil, fmt.Errorf("agent command %d already has a job waiting in this process; wait until it ends, then run the attempt again", id)
	}
	w := &waiter{ctx: ctx, job: job, done: make(chan struct{})}
	k.waiters[id] = w
	k.refuse(id, w)
	if w.state == waiterQueued {
		k.signal()
	}
	return w, nil
}

// withdraw settles w with err and takes it from the desk, unless its attempt runs or it is
// settled already.
func (k *Desk) withdraw(id int64, w *waiter, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if w.state == waiterQueued {
		k.drop(id, w)
		w.settle(err)
	}
}

// drop takes w from the desk. The caller holds k.mu.
func (k *Desk) drop(id int64, w *waiter) {
	if k.waiters[id] == w {
		delete(k.waiters, id)
	}
}

// wait leaves job at the desk for the queued command id and returns when Execute has run it,
// or when it can no longer start. An error says how the attempt ended or why it did not start.
func (k *Desk) wait(ctx context.Context, d Deps, id int64, job Job) error {
	w, err := k.register(ctx, id, job)
	if err != nil {
		return err
	}
	// The queue is read too: a command that another process ended never reaches Execute.
	poll := d.Poll
	if poll <= 0 {
		poll = DefaultPoll
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	sctx := context.WithoutCancel(ctx)
	ended := ctx.Done()
	for {
		select {
		case <-w.done:
			if !errors.Is(w.err, ErrPaused) {
				return w.err
			}
			return errors.Join(w.err, k.skipPaused(sctx, d, id, w))
		case <-ended:
			k.withdraw(id, w, fmt.Errorf("agent command %d is still queued: %w", id, ctx.Err()))
			ended = nil // an attempt that runs is under ctx: Execute settles w
		case <-t.C:
			cur, err := d.Store.CommandByID(sctx, id)
			if err != nil {
				k.withdraw(id, w, err)
			} else if cur.State != store.CommandQueued && cur.State != store.CommandRunning {
				k.withdraw(id, w, endedElsewhere(cur))
			}
		}
	}
}

// skipPaused skips the queued command id of w, refused by a pause. A command the executor has
// claimed meanwhile is left with w at the desk: Execute skips it.
func (k *Desk) skipPaused(ctx context.Context, d Deps, id int64, w *waiter) error {
	skipped, err := d.Store.AbandonCommand(ctx, id, w.err.Error(), d.now())
	if err != nil {
		return err
	}
	if skipped {
		k.mu.Lock()
		defer k.mu.Unlock()
		k.drop(id, w)
	}
	return nil
}

// Execute starts, runs and ends cmd, a command the executor has claimed, and wakes its waiter
// with the error it returns. The job runs under the waiter's context and stops when ctx ends
// too. When the job returns ErrNotReady, or ctx ends before the start, the command is queued
// again and its job stays registered. A command whose waiter has left is queued again and
// ErrNotReady is returned; one whose waiter was refused by a pause is skipped and ErrPaused is
// returned.
func (k *Desk) Execute(ctx context.Context, d Deps, cmd store.Command) error {
	sctx := context.WithoutCancel(ctx)
	k.mu.Lock()
	w := k.waiters[cmd.ID]
	switch {
	case w == nil:
		k.mu.Unlock()
		if err := d.Store.RequeueCommand(sctx, cmd.ID); err != nil {
			return fmt.Errorf("run agent command %d: no job waits for it: %w", cmd.ID, err)
		}
		return fmt.Errorf("run agent command %d: no job waits for it, it is queued again: %w", cmd.ID, ErrNotReady)
	case w.state == waiterRunning:
		k.mu.Unlock()
		return fmt.Errorf("run agent command %d: its attempt already runs; execute a claimed command once", cmd.ID)
	case w.state == waiterSettled:
		k.drop(cmd.ID, w)
		k.mu.Unlock()
		if err := d.Store.SkipCommand(sctx, cmd.ID, w.err.Error(), d.now()); err != nil {
			return fmt.Errorf("run agent command %d: %w", cmd.ID, err)
		}
		return fmt.Errorf("run agent command %d: %w", cmd.ID, w.err)
	}
	w.state = waiterRunning
	k.mu.Unlock()

	rctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()
	if ctx.Err() != nil {
		cancel() // AfterFunc may not have run yet
	}
	started := false
	job := w.job
	job.Run = func(ctx context.Context) (End, error) {
		started = true
		end, err := w.job.Run(ctx)
		// Before the command ends, so that no attempt of the runner starts in its place.
		if end.PauseRunner != "" {
			k.Pause(end.PauseRunner)
		}
		return end, err
	}
	_, err := runClaimed(rctx, d, cmd, job)

	k.mu.Lock()
	defer k.mu.Unlock()
	if errors.Is(err, ErrNotReady) || !started && rctx.Err() != nil && errors.Is(err, rctx.Err()) {
		// Queued again. What was refused while Execute had the command is refused now.
		w.state = waiterQueued
		k.refuse(cmd.ID, w)
		return err
	}
	k.drop(cmd.ID, w)
	w.settle(err)
	k.signal()
	return err
}
