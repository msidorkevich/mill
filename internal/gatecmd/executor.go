package gatecmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// DefaultExecutorPoll is how often an Executor looks for queued gate commands in production.
const DefaultExecutorPoll = 500 * time.Millisecond

// Executor runs the queued gate commands of a store: each under a gate slot shared with
// every mill process on the database, at most max_parallel_gates at once.
type Executor struct {
	Deps    Deps
	Claimer store.Claimer // the holder of the commands it claims
	// Poll is how often it looks for queued gate commands, and whether a running one was
	// stopped; 0 means DefaultExecutorPoll.
	Poll time.Duration
	// MaxGates returns max_parallel_gates, read on every poll; nil means the config's. A value
	// below 1 counts as 1.
	MaxGates func() int
}

// Run claims and runs gate commands until ctx ends. Each poll it claims queued gate commands
// (of kind store.CommandGate only) while a gate slot is free, taking the slot with
// store.KeeperGatePriority for a command of priority above 0, so such a command gets a freed
// slot before older ones. Each claimed command runs through RunQueued on its own goroutine
// and keeps its slot until it has ended in the store: a command RunQueued could not end is
// failed with the error, or queued again when ctx ended during it. A command that ended in the
// store while it runs (store.StopCommand) has its processes stopped and stays as it ended. When
// ctx ends Run stops claiming, waits for the running commands and returns nil. An error of the
// store (reading the queue, taking or releasing a slot, claiming or ending a command) stops
// claiming and is returned once the running commands have ended.
func (e *Executor) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	failed := make(chan struct{})
	var failOnce sync.Once
	fail := func(err error) {
		mu.Lock()
		errs = append(errs, err)
		mu.Unlock()
		failOnce.Do(func() { close(failed) })
	}
	done := func() error {
		wg.Wait()
		mu.Lock()
		defer mu.Unlock()
		return errors.Join(errs...)
	}
	t := time.NewTicker(e.poll())
	defer t.Stop()
	for {
		if err := e.startAll(ctx, &wg, fail); err != nil {
			fail(err)
		}
		select {
		case <-ctx.Done():
			return done()
		case <-failed:
			return done()
		case <-t.C:
		}
	}
}

// startAll claims and starts queued gate commands while a gate slot is free.
func (e *Executor) startAll(ctx context.Context, wg *sync.WaitGroup, fail func(error)) error {
	// The store calls do not end with ctx: a claim in progress when ctx ends completes, and its
	// command runs (and is queued again at once) like any other running command.
	bg := context.WithoutCancel(ctx)
	for ctx.Err() == nil {
		ws, err := e.Deps.Store.CommandQueue(bg)
		if err != nil {
			return fmt.Errorf("gate executor: read the command queue: %w", err)
		}
		next, found := store.Command{}, false
		for _, w := range ws {
			if w.State != store.CommandQueued || w.Kind != store.CommandGate {
				continue
			}
			if !found || slotPriority(w) > slotPriority(next) {
				next, found = w, true
			}
		}
		if !found {
			return nil
		}
		h := store.GateHolder{TaskID: next.TaskID, PID: os.Getpid(), Priority: slotPriority(next)}
		release, ok, err := e.Deps.Store.TryGateSlot(bg, h, e.maxGates())
		if err != nil {
			return fmt.Errorf("gate executor: take a gate slot for gate command %d: %w", next.ID, err)
		}
		if !ok {
			return nil
		}
		cmd, ok, err := e.Deps.Store.ClaimCommand(bg, e.Claimer, e.Deps.now(), store.ClaimFilter{Kinds: []string{store.CommandGate}})
		if err != nil || !ok {
			var rerr error
			if relErr := release(); relErr != nil {
				rerr = fmt.Errorf("gate executor: release the gate slot taken for a claim: %w", relErr)
			}
			if err != nil {
				return errors.Join(fmt.Errorf("gate executor: claim a gate command: %w", err), rerr)
			}
			return rerr
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.runOne(ctx, cmd, release); err != nil {
				fail(err)
			}
		}()
	}
	return nil
}

// runOne runs the claimed command cmd, ends it in the store when neither RunQueued nor a stop
// (store.StopCommand) did, and then releases its gate slot. A stop ends the gate's processes at
// the next poll.
func (e *Executor) runOne(ctx context.Context, cmd store.Command, release func() error) error {
	var errs []error
	if err := e.runWatched(ctx, cmd); err != nil {
		bg := context.WithoutCancel(ctx)
		switch {
		case e.stopped(bg, cmd.ID):
		case ctx.Err() != nil:
			if rerr := e.Deps.Store.RequeueCommand(bg, cmd.ID); rerr == nil {
				e.Deps.logf("gate %d: interrupted; queued again", cmd.ID)
			} else if !e.stopped(bg, cmd.ID) { // a stop may have come between the read and the requeue
				errs = append(errs, fmt.Errorf("gate executor: queue gate command %d again after it was interrupted: %w", cmd.ID, rerr))
			}
		default:
			e.Deps.logf("gate %d: %v", cmd.ID, err)
			ferr := e.Deps.Store.FinishCommand(bg, cmd.ID, store.CommandFailed, "the gate could not run: "+err.Error(), "", e.Deps.now())
			if ferr != nil && !e.stopped(bg, cmd.ID) {
				errs = append(errs, fmt.Errorf("gate executor: fail gate command %d after %v: %w", cmd.ID, err, ferr))
			}
		}
	}
	if err := release(); err != nil {
		errs = append(errs, fmt.Errorf("gate executor: release the gate slot of gate command %d: %w", cmd.ID, err))
	}
	return errors.Join(errs...)
}

// runWatched runs cmd through RunQueued and interrupts it once the command has ended in the
// store meanwhile, which it reads every poll. A failed read is logged and tried again at the
// next poll. The watcher has ended when runWatched returns.
func (e *Executor) runWatched(ctx context.Context, cmd store.Command) error {
	ctx, cancel := context.WithCancel(ctx)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		t := time.NewTicker(e.poll())
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			c, err := e.Deps.Store.CommandByID(ctx, cmd.ID)
			switch {
			case ctx.Err() != nil:
				return
			case err != nil:
				e.Deps.logf("gate %d: check whether it was stopped: %v; trying again at the next poll", cmd.ID, err)
			case ended(c.State):
				cancel()
				return
			}
		}
	}()
	defer func() {
		cancel()
		<-watched
	}()
	_, err := RunQueued(ctx, e.Deps, cmd)
	return err
}

// stopped reports whether the command id, whose run returned an error, has already ended in
// the store, and logs its outcome then. A failed read is logged and counts as not ended:
// queueing the command again or failing it checks its state itself.
func (e *Executor) stopped(ctx context.Context, id int64) bool {
	c, err := e.Deps.Store.CommandByID(ctx, id)
	if err != nil {
		e.Deps.logf("gate %d: check whether it was stopped: %v", id, err)
		return false
	}
	if !ended(c.State) {
		return false
	}
	e.Deps.logf("gate %d: stopped: %s", id, c.Outcome)
	return true
}

// poll is Poll, or DefaultExecutorPoll when it is not set.
func (e *Executor) poll() time.Duration {
	if e.Poll <= 0 {
		return DefaultExecutorPoll
	}
	return e.Poll
}

// slotPriority is the gate slot priority of gate command w: store.KeeperGatePriority for a
// command of priority above 0, 0 otherwise.
func slotPriority(w store.Command) int {
	if w.Priority > 0 {
		return store.KeeperGatePriority
	}
	return 0
}

// maxGates is max_parallel_gates, at least 1.
func (e *Executor) maxGates() int {
	n := 0
	if e.MaxGates != nil {
		n = e.MaxGates()
	} else if e.Deps.Config != nil {
		n = e.Deps.Config().MaxParallelGates
	}
	if n < 1 {
		return 1
	}
	return n
}
