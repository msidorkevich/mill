// Package scheduler runs approved goals' tasks and single tasks in dependency order, several at
// a time.
package scheduler

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/graph"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/reach"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/waits"
)

// Reasons the scheduler writes.
const (
	ReasonRetry       = "retry requested"
	ReasonInterrupted = "interrupted" // set by the pipeline on a cancelled task
	ReasonLimitReset  = "usage limit reset"
)

// EventTaskRequeued is the event appended when a running task is interrupted because a
// dependency was reopened and put back to pending. Its data is {"dependency": <id>}.
const EventTaskRequeued = "task-requeued"

// Waits for a usage limit to reset (--wait-on-limit).
const (
	// LimitResetSlack is added to a known reset time before resuming.
	LimitResetSlack = time.Minute
	// LimitUnknownWait is how long to wait when the reset time is unknown.
	LimitUnknownWait = 15 * time.Minute
	// DefaultLimitPollInterval is the longest single sleep of the limit wait when
	// Scheduler.LimitPollInterval is zero.
	DefaultLimitPollInterval = 30 * time.Second
)

// Scheduler runs the tasks of goals and single tasks.
type Scheduler struct {
	Store *store.Store
	// MaxParallel bounds the tasks running an agent at the same time. A task in its gate (or
	// waiting for a gate slot) holds no agent slot; the pipeline waits for one again before
	// its next agent phase.
	MaxParallel int
	// MaxInFlight bounds the tasks started and not yet finished, keeper work items included;
	// zero means MaxParallel. A running task waiting for a gate slot or for load does not
	// count against it.
	MaxInFlight int
	// Claimer claims each task before it starts; defaults to store.NewClaimer("run").
	Claimer store.Claimer
	// RunTask runs one task to its end and writes its status to the store.
	RunTask func(ctx context.Context, taskID string) (pipeline.Outcome, error)
	// FollowTask, when set, runs a verified task one of whose dependencies got a new head (its
	// branch does not contain that head) through the pipeline's follow entry: the task is moved
	// onto the new head, gated and verified, and the implementer runs only when one of those
	// fails. It starts once every dependency is done again, dependencies first. A FollowTask
	// that returns an error puts the task back to pending for an implementer attempt. Nil puts
	// such a task back to pending at once, re-prepared before it starts again.
	FollowTask func(ctx context.Context, taskID string) (pipeline.Outcome, error)
	// Out receives progress lines; nil discards. Each line is written whole under a lock.
	Out io.Writer
	// Now is the clock; defaults to time.Now.
	Now func() time.Time
	// Sleep waits for d or until ctx ends, returning ctx.Err() then; defaults to a timer.
	Sleep func(ctx context.Context, d time.Duration) error
	// NextRunner names the runner the next agent of a task runs on (the pipeline's
	// NextRunner). While a runner is limited or logged out, only tasks whose next agent runs on
	// another runner start. Nil treats every task's runner as unknown: any hold stops all starts.
	NextRunner func(ctx context.Context, taskID string) (string, error)
	// LimitPollInterval is the longest single Sleep while waiting for a usage limit to reset
	// (--wait-on-limit). The wait compares wall-clock time after each slice, so a machine
	// that slept resumes within one slice. Defaults to DefaultLimitPollInterval when zero.
	LimitPollInterval time.Duration
	// Limits, when set, gives the live max_parallel, max_in_flight (zero means max_parallel)
	// and max_parallel_gates; Run reads it before each round of starts. A raised limit lets
	// more tasks start at once; a lowered one only stops new starts: running agents and gates
	// go on. The agent slots, shared ones (Slots) too, are resized to max_parallel. Gates are
	// bounded by the pipeline, which takes max_parallel_gates from the config it snapshots
	// for each task, so Run does not use that value. Limits that are not valid are printed
	// and the previous ones kept. MaxParallel and MaxInFlight are the limits Run starts with.
	Limits func() (maxParallel, maxInFlight, maxParallelGates int)
	// BatteryAgents, when set, gives the agent cap battery mode puts on Limits now, or 0 when
	// battery mode gives none. While it is above 0 the wait for the in-flight bound
	// names battery mode instead of max_in_flight. Run reads it with Limits.
	BatteryAgents func() int
	// batteryAgents is the value BatteryAgents last gave; zero until then. Run resets it.
	batteryAgents int
	// liveInFlight is the in-flight bound Limits last gave (max_parallel when max_in_flight
	// is unset); zero until then. badLimits are the last limits Limits gave that were not
	// valid, printed once. Run resets both.
	liveInFlight int
	badLimits    *[2]int
	// MaxParallelGates bounds the gate commands of the run (and every other gate on this
	// database) running at the same time, through store.TryGateSlot; zero means 1. Limits
	// overrides it with each live max_parallel_gates above 0.
	MaxParallelGates int
	// liveGates is the max_parallel_gates Limits last gave above 0; zero until then. Run
	// resets it.
	liveGates int
	// Slots, when set, are the agent slots Run uses instead of making its own, so other work
	// in the same process that takes a slot (AgentSlots.TryTake) counts against MaxParallel.
	// They must have been made with NewAgentSlots(MaxParallel), unless Limits is set: Run
	// then resizes them to MaxParallel and later to each live max_parallel.
	Slots *AgentSlots
	// LoadHold, when set, reports whether a gate waits for the machine load, or another
	// reason holds new work (the battery below battery_min_level). While it does, the run
	// starts no agent: no new task, and no next agent phase of a running task. Running
	// agents and gates continue; the run asks again at its poll interval. An error is printed
	// and holds the start too. Nil holds nothing.
	LoadHold func(ctx context.Context) (bool, error)
	// Gates, when set, gives the deps of the gate executor Run starts for its lifetime, so the
	// gate commands its tasks queue are run, unless RunOptions.Commands runs them itself
	// (GateRunner). Nil starts none: the gate commands are left to another process.
	Gates func() (gatecmd.Deps, error)
	// Desk is where pipelines leave the jobs of their queued agent commands; Run starts those
	// commands (startAgents). Run closes it when it ends, so each Run needs a new one. Nil makes
	// Run use its own.
	Desk *agentcmd.Desk

	outMu sync.Mutex
}

// Options change how a goal is run.
type Options struct {
	// RetryBlocked puts every blocked or failed task back to pending before scheduling.
	RetryBlocked bool
	// WaitOnLimit waits for a usage limit to reset and continues, instead of ending the goal
	// blocked.
	WaitOnLimit bool
	// Awake, when set, is the sleep assertion the run holds while work is in flight: acquired
	// when a task starts (its agent attempts and gates) and when a keeper work item starts,
	// released when it ends. With nothing in flight it is not held. Nil holds none.
	Awake Awake
	// Reprepare, when set, moves a task retried by RetryBlocked onto its current dependencies
	// (or base) before it runs, as `mill task rebase` does. It is called, with the task
	// claimed, only for a task whose branch no longer contains a dependency's branch head (or,
	// without dependencies, the tip of BaseBranch; for a landed dependency, the tip of
	// BaseBranch on Remote). A task held for a flaky gate, or blocked by a failed publish
	// (Task.PublishBlocked), is always passed, still blocked: Reprepare gives it its status back
	// or publishes it. RepoDir is the repository the branches are read from.
	Reprepare  func(ctx context.Context, t store.Task) error
	RepoDir    string
	BaseBranch string
	Remote     string
	// BaseCheck, when set, is called once right before a task retried by RetryBlocked starts,
	// only for a task whose last block came from its gate failing on its starting point (see
	// blockedOnBase). A non-empty reason (the base is still failing) blocks the task again in
	// phase gate with that reason instead of starting it, so no implementer attempt is spent; an
	// error blocks it too. An empty reason starts it as usual.
	BaseCheck func(ctx context.Context, t store.Task) (reason string, err error)
	// BringUpToDate, when set, is called once right before a task blocked by a flaky gate starts
	// again (see pipeline.FlakyBlockPending), whoever put it back to pending, to move it onto
	// its current dependencies or base. A reason or an error blocks the task as one of
	// BaseCheck does. BaseCheck is not called for such a task.
	BringUpToDate func(ctx context.Context, t store.Task) (reason string, err error)
	// Reach, when set, reports whether the API and origin can be reached (nil when they can).
	// After a task ends unreachable (pipeline.Outcome.Unreachable) the run is held: it starts
	// no task and no keeper work, records a store.RunHold for RepoDir and calls Reach every
	// poll interval; running tasks finish. Once Reach returns nil the hold ends, the tasks that
	// ended unreachable go back to pending and OnReachable is called. The hold does not end
	// the run; cancelling ctx does. Nil ends the run once running tasks finish, as a usage
	// limit without WaitOnLimit does.
	Reach func(ctx context.Context) error
	// OnReachable, when set, is called once each time an unreachable hold ends. An error ends
	// the run.
	OnReachable func(ctx context.Context) error
	// HostCheck, when set, reports whether the host workers run on works (nil when it does).
	// After a task ends with a host failure (pipeline.Outcome.HostFailed) it is called once:
	// when it passes the task goes back to pending at once, no attempt spent; when it fails
	// the run is held as for Reach: it starts no task and no keeper work, records a
	// store.RunHold of kind store.RunHoldHost for RepoDir and calls HostCheck each loop pass.
	// Once it passes the hold ends and the tasks still blocked by the host go back to
	// pending. Nil leaves a host-failed task blocked, with no hold. A keeper work item whose
	// run fails with host.ErrHost is handled the same way: it is queued again, its task never
	// blocked, and the next pass after the check passed runs it again.
	HostCheck func(ctx context.Context) error
	// KeeperHost, when set with HostCheck, carries the host failures of keeper steps run
	// outside the scheduler (the merge timer's keeper pass) into the run: each is handled as
	// a keeper work item's host failure, and KeeperHost.Held reports the hold to the step.
	KeeperHost *KeeperHost
	// BaseReach, when set, finds what paths reach at head, the head of the red base branch
	// (reach.ReachPaths with the config's ci_reach_cmd). Each poll reads store.BaseCI for
	// RepoDir; while it is red, a ready pending task whose owns (reach.OwnPaths) reach a
	// failing package does not start, nor does any non-docs task while the reach is Unknown
	// or Everything, cannot be decided, or a failing check names no package. Such a task gets
	// a wait of kind store.WaitBaseRed. BaseReach runs at most once per
	// task per base head. Once the base is no longer red those waits are cleared and the
	// tasks start. Running tasks, followed tasks and keeper work are not held. The base is
	// read again each RunOptions.PollInterval. Nil uses reach.ReachPaths in RepoDir with
	// ReachConfig, whose ci_reach_cmd tells what the owns reach.
	BaseReach func(ctx context.Context, head string, paths []string) (reach.Result, error)
	// ReachConfig is the config whose ci_reach_cmd (and gate environment) the default
	// BaseReach runs. Nil, or an empty ci_reach_cmd, makes the reach of owns that are not only
	// docs Unknown, so every non-docs task is held while the base is red.
	ReachConfig *config.Config
}

// EventGateBaseFailing is the event the pipeline's gate appends when every failing gate
// command fails on the task's starting point too.
const EventGateBaseFailing = "gate-base-failing"

// Result is how the goal ended.
type Result struct {
	GoalID string `json:"goal_id"`
	Status string `json:"status"` // done or blocked
	Reason string `json:"reason,omitempty"`
	// Started is set when the run started or retried a task of the goal.
	Started bool `json:"-"`
}

// AuthError ends a run in which an agent reported that its runner's login expired. Run returns
// it with the RunResult once running gates and agents have finished; the tasks that stopped
// for it are pending.
type AuthError struct {
	Runner string // the runner whose login expired; several are joined with ", "
	Goal   string // the goal the run was limited to, if any
}

func (e *AuthError) Error() string {
	next := "`mill run`"
	if e.Goal != "" {
		next = "`mill run " + e.Goal + "`"
	}
	names := strings.Split(e.Runner, ", ")
	if len(names) == 1 {
		return fmt.Sprintf("the %s login expired: %s, then %s", e.Runner, runner.AuthHint(e.Runner), next)
	}
	hints := make([]string, len(names))
	for i, n := range names {
		hints[i] = runner.AuthHint(n)
	}
	return fmt.Sprintf("the %s logins expired: %s, then %s", e.Runner, strings.Join(hints, " and "), next)
}

// InterruptedReason is the goal reason after a cancelled run.
func InterruptedReason(goalID string) string {
	return fmt.Sprintf("interrupted: run `mill run %s` to continue", goalID)
}

// Logf prints one line to the run's log (Out), whole, under the lock of its other lines.
func (s *Scheduler) Logf(format string, a ...any) { s.logf(format, a...) }

func (s *Scheduler) logf(format string, a ...any) {
	if s.Out == nil {
		return
	}
	line := fmt.Sprintf(format+"\n", a...)
	s.outMu.Lock()
	defer s.outMu.Unlock()
	io.WriteString(s.Out, line)
}

// agentSlots are the run's max_parallel agent slots. A task that returns from its gate and
// waits for a slot goes before a new start.
type agentSlots struct {
	mu      sync.Mutex
	max     int
	held    int
	waiting int
	// paused are the runners whose login expired: no agent of theirs starts any more. ""
	// pauses every runner.
	paused map[string]bool
	free   chan struct{} // closed and replaced on every release
	wake   chan struct{} // tells the run loop a slot was released; holds at most one signal
}

func newAgentSlots(n int) *agentSlots {
	return &agentSlots{max: n, paused: map[string]bool{}, free: make(chan struct{}), wake: make(chan struct{}, 1)}
}

// pausedLocked reports whether an agent of the named runner may not start. An unknown runner
// ("") is paused by any pause.
func (a *agentSlots) pausedLocked(name string) bool {
	return a.paused[""] || a.paused[name] || (name == "" && len(a.paused) > 0)
}

// heldCount is the number of slots held.
func (a *agentSlots) heldCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.held
}

// isPaused reports whether an agent of the named runner may not start.
func (a *agentSlots) isPaused(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pausedLocked(name)
}

// size is the number of slots.
func (a *agentSlots) size() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.max
}

// anyPaused reports whether some runner is paused.
func (a *agentSlots) anyPaused() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.paused) > 0
}

// tryTake takes a slot for a new task whose first agent runs on the named runner ("" when
// unknown) when one is free, no running task waits for one and that runner is not paused.
func (a *agentSlots) tryTake(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.held >= a.max || a.waiting > 0 || a.pausedLocked(name) {
		return false
	}
	a.held++
	return true
}

// take waits for a free slot for an agent of the named runner ("" when unknown) or for ctx to
// end. Once that runner is paused it returns pipeline.ErrAgentsPaused.
func (a *agentSlots) take(ctx context.Context, name string) error {
	a.mu.Lock()
	a.waiting++
	for a.held >= a.max || a.pausedLocked(name) {
		if a.pausedLocked(name) {
			a.waiting--
			a.mu.Unlock()
			return pipeline.ErrAgentsPaused
		}
		free := a.free
		a.mu.Unlock()
		select {
		case <-free:
		case <-ctx.Done():
			a.mu.Lock()
			a.waiting--
			a.mu.Unlock()
			return ctx.Err()
		}
		a.mu.Lock()
	}
	a.waiting--
	a.held++
	a.mu.Unlock()
	return nil
}

// setMax resizes the slots to n. A slot held above the new size stays held until it is
// released; only new takes wait for it. Growing wakes the takes that wait.
func (a *agentSlots) setMax(n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if n == a.max {
		return
	}
	grow := n > a.max
	a.max = n
	if grow {
		close(a.free)
		a.free = make(chan struct{})
	}
}

// pause stops every later start of an agent of the named runner ("" for every runner): tryTake
// fails and take, including a take already waiting, returns pipeline.ErrAgentsPaused. Slots
// already held stay held.
func (a *agentSlots) pause(name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.paused[name] {
		return
	}
	a.paused[name] = true
	close(a.free)
	a.free = make(chan struct{})
}

// release gives a slot back and tells the run loop it can start another task.
func (a *agentSlots) release() {
	a.untake()
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// untake gives back a slot that poll took for a task it then could not start. It wakes a
// task waiting for the slot but not the run loop, which would only poll again at once.
func (a *agentSlots) untake() {
	a.mu.Lock()
	a.held--
	close(a.free)
	a.free = make(chan struct{})
	a.mu.Unlock()
}

// AgentSlots are a run's max_parallel agent slots, shared with other work in the same process
// that runs an agent: a slot it holds is one the scheduler cannot give a task.
type AgentSlots struct {
	a *agentSlots
}

// NewAgentSlots returns n agent slots, all free. Pass them as Scheduler.Slots with
// MaxParallel n.
func NewAgentSlots(n int) *AgentSlots { return &AgentSlots{a: newAgentSlots(n)} }

// TryTake takes a free slot without waiting. It fails (ok false) when every slot is held,
// including one held by a task paused for its runner's login, or when a running task waits
// for a slot. release gives the slot back and wakes the scheduler to start another task; it
// is safe to call more than once.
func (s *AgentSlots) TryTake() (release func(), ok bool) {
	a := s.a
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.held >= a.max || a.waiting > 0 {
		return nil, false
	}
	a.held++
	var once sync.Once
	return func() { once.Do(a.release) }, true
}

// taskSlot is one running task's pipeline.AgentSlot.
type taskSlot struct {
	slots *agentSlots
	// hold, when set, waits until the run's load hold ends; it is called before a slot is
	// taken again for the task's next agent phase.
	hold func(ctx context.Context) error
	mu   sync.Mutex
	held bool
	// free is set while the task holds no agent slot; read without mu, which AcquireFor holds
	// while it waits.
	free atomic.Bool
	// ending is set once the task's run returned, before its slot is released.
	ending atomic.Bool
}

func (t *taskSlot) Acquire(ctx context.Context) error { return t.AcquireFor(ctx, "") }

// AcquireFor implements pipeline.RunnerSlot: it fails only when the named runner is paused.
func (t *taskSlot) AcquireFor(ctx context.Context, runnerName string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.held {
		return nil
	}
	if t.hold != nil {
		if err := t.hold(ctx); err != nil {
			return err
		}
	}
	if err := t.slots.take(ctx, runnerName); err != nil {
		return err
	}
	t.held = true
	t.free.Store(false)
	return nil
}

// PauseAgents implements pipeline.AgentPauser: the run starts no more agents.
func (t *taskSlot) PauseAgents() { t.slots.pause("") }

// PauseRunner implements pipeline.RunnerPauser: the run starts no more agents of the runner.
func (t *taskSlot) PauseRunner(name string) { t.slots.pause(name) }

func (t *taskSlot) Release() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.held {
		t.held = false
		t.free.Store(true)
		t.slots.release()
	}
}

type finished struct {
	id  string
	out pipeline.Outcome
	err error
	// work, when set, is the keeper work item that ended (id and out are unused); err is
	// what its Run returned.
	work *store.Command
	// agent, when set, is the agent command whose attempt ended (id, out and work are unused);
	// err is what Desk.Execute returned.
	agent *store.Command
	// interrupted is set when the keeper work's run failed after the run's context ended.
	interrupted bool
	// outcome is the keeper work item's outcome (OutcomeRunner), recorded when it ends done.
	outcome string
	// resultRef is the path under .mill/runs of what the item produced (ResultRunner).
	resultRef string
	// follow, for a task run through Scheduler.FollowTask, is the dependency it followed.
	follow string
}

func (s *Scheduler) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// waitUntilWallClock sleeps in slices of at most LimitPollInterval until the wall clock
// reaches resume (which must have no monotonic reading). It returns ctx's error if ctx ends.
func (s *Scheduler) waitUntilWallClock(ctx context.Context, resume time.Time) error {
	slice := s.LimitPollInterval
	if slice <= 0 {
		slice = DefaultLimitPollInterval
	}
	for {
		now := s.now().Round(0)
		if !now.Before(resume) {
			return nil
		}
		if err := s.sleep(ctx, min(slice, resume.Sub(now))); err != nil {
			return err
		}
	}
}

func (s *Scheduler) sleep(ctx context.Context, d time.Duration) error {
	if s.Sleep != nil {
		return s.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// limitHit records the tasks that hit one runner's usage limit and the latest known reset.
type limitHit struct {
	ids []string
	// reasons are the block reasons the tasks ended with; after the wait a task is set back
	// to pending only while it is still blocked with it.
	reasons  map[string]string
	resetsAt time.Time // zero when no task knew it
}

// DefaultPollInterval is how often Run reads the store for new work when RunOptions does
// not set it.
const DefaultPollInterval = 2 * time.Second

// RunOptions select the work Run does.
type RunOptions struct {
	Options
	// Goal, when set, runs only this goal's tasks (and those of Goals and TakeGoals).
	Goal string
	// Goals are extra goals a run limited to Goal covers besides it, such as goals joined to
	// an earlier run of it. Each must pass CheckGoal, as Goal must.
	Goals []string
	// TakeGoals, when set, is called once per loop iteration of a run limited to Goal (Task
	// empty), right before retry requests are taken, and returns goals to add to the run's
	// scope. A goal that fails CheckGoal is logged and skipped; an error ends the run.
	TakeGoals func(ctx context.Context) ([]string, error)
	// Task, when set, runs only this one task.
	Task string
	// PollInterval is how often the store is read for new work (a goal approved or a task
	// added mid-run, a claim released); defaults to DefaultPollInterval. Waited through Sleep.
	PollInterval time.Duration
	// Command, when set, is the queued keeper work the run starts next to tasks whenever
	// it has room; nil means none.
	Commands Commands
}

// Command is the keeper work queue a run takes items from.
type Commands interface {
	// Claim takes the next queued item and sets it running; ok is false when none is queued.
	Claim(ctx context.Context) (w store.Command, ok bool, err error)
	// Run does the claimed item. The scheduler records its end: done when it returns nil,
	// failed with the error text otherwise, and left running when the run was interrupted.
	Run(ctx context.Context, w store.Command) error
}

// GateRunner is implemented by a Commands that runs queued gate commands (store.CommandGate)
// itself. A run whose Commands reports RunsGates true starts no gate executor of its own.
type GateRunner interface {
	RunsGates() bool
}

// runsGates reports whether kw runs queued gate commands itself.
func runsGates(kw Commands) bool {
	r, ok := kw.(GateRunner)
	return ok && r.RunsGates()
}

// CommandTracker is implemented by a Command that records when a claimed item starts
// its work and what it waits on before then. A run claims through ClaimPending instead of
// Claim, so an item's running time does not count while it waits for an agent slot; Waiting
// records what a waiting item waits on whenever that changes, and Start records its start
// right before its run begins, also for an item that starts at once.
type CommandTracker interface {
	// ClaimPending takes the next queued item and sets it running without starting it.
	ClaimPending(ctx context.Context) (w store.Command, ok bool, err error)
	// Waiting records note as what claimed item w waits on.
	Waiting(ctx context.Context, w store.Command, note string) error
	// Start records that claimed item w starts its work now.
	Start(ctx context.Context, w store.Command) error
}

// RetryHeldRunner is implemented by a Command that runs store.CommandRetryHeld items
// itself. A retry queues such an item for a held task only when the run's Command
// implements it and RunsRetryHeld returns true; otherwise the task is re-prepared inline.
type RetryHeldRunner interface {
	RunsRetryHeld() bool
}

// OutcomeRunner is implemented by a Command whose items end with an outcome worth
// recording: RunOutcome does the claimed item as Run does, and the outcome it returns is
// stored with the item when it ends done.
type OutcomeRunner interface {
	RunOutcome(ctx context.Context, w store.Command) (outcome string, err error)
}

// KindClaimer is implemented by a Commands that can claim only commands of some kinds. A run
// claims through ClaimKinds instead of Claim and ClaimPending, with the kinds of the slot
// classes that have room; pending is set when the Commands is a CommandTracker, for a claim
// that does not start the command (as ClaimPending).
type KindClaimer interface {
	ClaimKinds(ctx context.Context, f store.ClaimFilter, pending bool) (w store.Command, ok bool, err error)
}

// ResultRunner is implemented by a Commands whose commands produce a result under .mill/runs:
// RunResult does the claimed command as RunOutcome does and also returns that result's path,
// stored with the command when it ends done.
type ResultRunner interface {
	RunResult(ctx context.Context, w store.Command) (outcome, resultRef string, err error)
}

// onLoop is ctx for what the run does on its own loop (Options.Reprepare, BaseCheck,
// BringUpToDate, OnReachable). When the loop is what starts the queued gate commands (kw runs
// them), the gate end is taken out of it: a gate there runs at once, as waiting for a queued
// one would hold the loop that has to start it.
func onLoop(ctx context.Context, kw Commands) context.Context {
	if !runsGates(kw) {
		return ctx
	}
	return pipeline.WithGateEnd(ctx, nil)
}

// ErrCommandSkipped is returned (wrapped) by a Commands run that skipped its command: the run
// recorded the skip itself (store.SkipCommand), and the scheduler only releases the
// command's slots and records its end event.
var ErrCommandSkipped = errors.New("command skipped")

// runCommandResult runs claimed command w with kw, through RunResult when kw implements
// ResultRunner, otherwise through RunCommand with no result.
func runCommandResult(ctx context.Context, kw Commands, w store.Command) (outcome, resultRef string, err error) {
	if r, ok := kw.(ResultRunner); ok {
		return r.RunResult(ctx, w)
	}
	outcome, err = RunCommand(ctx, kw, w)
	return outcome, "", err
}

// RunCommand runs claimed item w with kw: through RunOutcome when kw implements
// OutcomeRunner, otherwise through Run with no outcome.
func RunCommand(ctx context.Context, kw Commands, w store.Command) (string, error) {
	if r, ok := kw.(OutcomeRunner); ok {
		return r.RunOutcome(ctx, w)
	}
	return "", kw.Run(ctx, w)
}

// runsRetryHeld reports whether kw runs retry-held keeper work items itself.
func runsRetryHeld(kw Commands) bool {
	r, ok := kw.(RetryHeldRunner)
	return ok && r.RunsRetryHeld()
}

// TaskResult is how a single task (one without a goal) ended.
type TaskResult struct {
	TaskID string `json:"task_id"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// RunResult is how each goal Run worked on ended, in the order Run took them up, and the
// final status of each single task it ran.
type RunResult struct {
	Goals []Result     `json:"goals"`
	Tasks []TaskResult `json:"tasks"`
}

// RunGoal runs the goal's tasks until every task is verified (the goal becomes done) or
// nothing more can start (the goal becomes blocked). Cancelling ctx stops new starts, waits
// for running tasks and leaves the goal blocked so a later run continues it. A returned
// error means mill itself failed; running tasks have finished by then.
func (s *Scheduler) RunGoal(ctx context.Context, goalID string, o Options) (Result, error) {
	rr, err := s.Run(ctx, RunOptions{Options: o, Goal: goalID})
	if err != nil {
		return Result{}, err
	}
	for _, r := range rr.Goals {
		if r.GoalID == goalID {
			return r, nil
		}
	}
	return Result{}, fmt.Errorf("goal %s: the run ended without a result for it; run `mill run %s` again", goalID, goalID)
}

// runState is one Run's bookkeeping.
type runState struct {
	o       RunOptions
	claimer store.Claimer
	running map[string]store.Task
	// keeper are the keeper work items running, by id; each counts against max_in_flight.
	keeper map[int64]store.Command
	// desk holds the jobs of the queued agent commands that wait for this run to start them.
	desk *agentcmd.Desk
	// agents are the agent commands running, by id, each under an agent slot. One whose task
	// does not count in flight otherwise counts itself.
	agents map[int64]store.Command
	// agentClaimer holds the running agent commands.
	agentClaimer store.Claimer
	// agentsWaiting is set when the latest poll left an agent command with a job at the desk
	// queued: what it waits on may end without a signal.
	agentsWaiting bool
	// keeperWait are ci-fix items claimed while no agent slot was free, oldest first: running
	// in the store under this run, each starts once a poll finds a slot for it. They do not
	// count in flight and hold back no other item. When the run ends they go back to queued.
	keeperWait []store.Command
	// keeperNotes are the waiting notes last recorded (CommandTracker.Waiting) for the
	// items in keeperWait, by id.
	keeperNotes map[int64]string
	// gateSlots are the release functions of the gate slots held by running gate commands,
	// by command id; each is called once its command has ended in the store.
	gateSlots map[int64]func() error
	// cancels cancels each running task's own context, so one task can be interrupted alone.
	cancels map[string]context.CancelFunc
	// reopened names, for a running task one of whose dependencies was reopened, that
	// dependency, so the reopen is logged once while the task's attempt goes on.
	reopened map[string]string
	// rebase are tasks requeued for a reopened dependency: before they start again they are
	// re-prepared onto the dependency's new head.
	rebase map[string]bool
	// follow are verified tasks, with the dependency that got a new head, to run through
	// Scheduler.FollowTask once every dependency is done again and followed itself.
	follow map[string]string
	// depHeads are, for each task started in this run, its dependencies' branch heads (from
	// the store) when it started; finish requeues a task that ends blocked or failed after one
	// of them was reopened or moved.
	depHeads map[string][]depHead
	// stackedOn names, for a rebase task whose run stacked it on a sibling, that sibling.
	stackedOn map[string]string
	// deferred are tasks --retry-blocked put back to pending while a dependency of theirs was
	// not finished, with the RestackBlockedFrom they had: they are re-prepared right before
	// they start, once every dependency is verified again.
	deferred map[string]string
	// held are tasks that keep their approval when retried (see keepsApproval) and that
	// --retry-blocked left blocked because a dependency of theirs was not finished, parents
	// first: poll retries them once every dependency is verified again.
	held []string
	// baseCheck are tasks --retry-blocked put back to pending whose last block came from the
	// gate failing on their starting point: Options.BaseCheck is called once before they start.
	baseCheck map[string]bool
	// ancestorHolds name, for a pending task whose step before its start failed while an
	// ancestor was being redone, that ancestor (see holdForAncestor): the task does not start,
	// nor is the step run again, until the ancestor is done.
	ancestorHolds map[string]string
	// upToDate are pending tasks Options.BringUpToDate has moved and that have not started
	// since, say because they are busy: they are not moved again.
	upToDate map[string]bool
	// stuck are tasks that ran in this run and were still pending right after their run
	// ended; none starts again. A task that left pending and was reopened later runs again.
	stuck map[string]bool
	done  chan finished
	// limits are, per runner name, the tasks that hit its usage limit: no task whose next
	// agent runs on a limited runner starts. A limit of an unknown runner ("") holds every one.
	limits map[string]*limitHit
	// auth are the runners whose login expired: no agent of theirs starts, and the run ends
	// once nothing else can start and running tasks have finished.
	auth map[string]bool
	// scope are the goals a goal-limited run covers (Goal, Goals and those TakeGoals
	// returned); nil in a run of every goal.
	scope map[string]bool
	// flakySeq is the last flaky-fix-auto-approved event takeFlakyFixGoals has looked at;
	// a goal-limited run starts at the newest one, so it takes only those approved during it.
	flakySeq int64
	// goals this run works on and has not ended yet, and the order goals were taken up.
	open    map[string]bool
	order   []string
	results map[string]Result
	started map[string]bool // goals a task of which this run started or retried
	marked  map[string]bool // goals set running by this run since they were last ended
	singles []string        // single tasks started, in start order
	busy    map[string]bool // busy tasks already logged
	// waits are the waits this run last recorded, per task; a task without one has no entry.
	waits map[string]store.Wait
	// doneBefore says, for a dependency that is not done, whether it was done before; it is
	// read from its events once and forgotten when it is done.
	doneBefore map[string]bool
	slots      *agentSlots
	// load is where the run stands with Scheduler.LoadHold.
	load loadHold
	// unreach is the hold after a task could not reach the API or origin; nil when none.
	unreach *unreachHold
	// host is the hold after a task ended because the host did not work; nil when none.
	host *hostHold
	// base are the hold decisions for the head of the red base branch; nil while the base is
	// not red.
	base *baseHold
	// gateWaiting are the tasks whose stored phase, as the latest poll read it, is
	// store.PhaseGateWait (and not inGate) or store.PhaseLoadWait; those running do not count in inFlight.
	gateWaiting map[string]bool
	// inGate are the tasks in store.PhaseGateWait whose gate command a poll saw running (or
	// queued with a gate slot free): they are in their gate and count in inFlight until they
	// leave the phase.
	inGate map[string]bool
	// taskSlots are the agent slots of the running tasks.
	taskSlots map[string]*taskSlot
}

// inFlight is the number of tasks, keeper work items and agent commands of neither that are
// started and not yet finished and count against max_in_flight: a running task whose phase (as the latest poll read it) is
// waiting for a gate slot or for load is left out, so it does not hold back other starts.
func (st *runState) inFlight() int {
	n := len(st.running) - st.gateWaitingRunning()
	for _, w := range st.keeper {
		if !st.ownGate(w) {
			n++
		}
	}
	for _, c := range st.agents {
		if !st.countsInFlight(c.TaskID) {
			n++
		}
	}
	return n
}

// ownGate reports whether w is a gate command of a task the run has in flight: it takes no
// in-flight unit of its own.
func (st *runState) ownGate(w store.Command) bool {
	if w.Kind != store.CommandGate || w.TaskID == "" {
		return false
	}
	_, ok := st.running[w.TaskID]
	return ok
}

// headGate reports whether w is a gate command of priority above 0: the gate of a head that is
// done (a re-gate, a publish gate, a combined probe). A task or keeper item in flight may be
// waiting for it, whatever task it is of, so it starts with a gate slot alone.
func headGate(w store.Command) bool {
	return w.Kind == store.CommandGate && w.Priority > 0
}

// gateWaitingRunning is the number of running tasks in st.gateWaiting.
func (st *runState) gateWaitingRunning() int {
	n := 0
	for id := range st.running {
		if st.gateWaiting[id] {
			n++
		}
	}
	return n
}

// slotFreedNotWaiting reports whether a running task that is not ending holds no agent slot
// and the latest poll did not see it waiting for a gate or for load: it may be about to, which
// makes room in flight.
func (st *runState) slotFreedNotWaiting() bool {
	for id := range st.running {
		if sl := st.taskSlots[id]; sl != nil && sl.free.Load() && !sl.ending.Load() && !st.gateWaiting[id] {
			return true
		}
	}
	return false
}

// waitFull waits, while max_in_flight is reached, for a task or keeper work item to end. It
// returns false instead once a running task gave back its agent slot without ending: it may be
// on its way to waiting for a gate, which the next poll sees. So it does when the desk wakes
// the run: an attempt of a task in flight may start.
func (st *runState) waitFull() (finished, bool) {
	for {
		select {
		case f := <-st.done:
			return f, true
		case <-st.slots.wake:
			if st.slotFreedNotWaiting() {
				return finished{}, false
			}
		case <-st.desk.Wake():
			return finished{}, false
		}
	}
}

// active is the number of tasks, keeper work items and agent commands started and not yet
// finished, whatever their phase.
func (st *runState) active() int { return len(st.running) + len(st.keeper) + len(st.agents) }

// holding reports whether some runner is limited or logged out.
func (st *runState) holding() bool { return len(st.limits) > 0 || len(st.auth) > 0 }

// heldRunner reports whether no agent of the named runner may start: it is limited or logged
// out. An unknown runner ("") is held by any hold, and a hold of an unknown runner holds all.
func (st *runState) heldRunner(name string) bool {
	if name == "" {
		return st.holding()
	}
	_, l := st.limits[name]
	_, any := st.limits[""]
	return l || any || st.auth[name] || st.auth[""]
}

// limited reports whether the task hit a usage limit in this run and was not released since.
func (st *runState) limited(id string) bool {
	for _, h := range st.limits {
		if slices.Contains(h.ids, id) {
			return true
		}
	}
	return false
}

// authRunners are the logged-out runners, sorted.
func (st *runState) authRunners() []string {
	names := make([]string, 0, len(st.auth))
	for n := range st.auth {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// limitedRunners are the limited runners, sorted.
func (st *runState) limitedRunners() []string {
	names := make([]string, 0, len(st.limits))
	for n := range st.limits {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// nextRunner names the runner the task's next agent runs on, "" when unknown. It is only
// looked up while some runner is held: otherwise every runner may start.
func (s *Scheduler) nextRunner(bg context.Context, st *runState, id string) (string, error) {
	if s.NextRunner == nil || (!st.holding() && !st.slots.anyPaused()) {
		return "", nil
	}
	return s.NextRunner(bg, id)
}

// depHead is a dependency's branch head as the store recorded it ("" when it had no branch).
type depHead struct {
	id, sha string
}

func (st *runState) take(goalID string) {
	if _, seen := st.results[goalID]; !seen && !st.open[goalID] {
		st.order = append(st.order, goalID)
	}
	st.open[goalID] = true
}

func (st *runState) selected(t store.Task) bool {
	return st.inScope(t.GoalID) && (st.o.Task == "" || t.ID == st.o.Task)
}

// inScope reports whether the run covers the goal: every goal in a run of every goal, else
// the goals in st.scope.
func (st *runState) inScope(goalID string) bool {
	return st.scope == nil || st.scope[goalID]
}

// Run runs pending tasks of every approved, running or blocked goal (and of done goals with
// an unfinished task) and pending single tasks, narrowed by o.Goal and o.Task, with
// max_parallel, owns overlap and dependencies applied across all of them. It reads the store
// again every poll interval while it runs, so work added mid-run is started. Each goal ends
// done or blocked as soon as it has nothing running and nothing more it can start. Run returns
// when nothing is running and nothing more can start, or after ctx is cancelled and running
// tasks have finished (the goals it was working on then end blocked as interrupted). A returned
// error means mill itself failed; running tasks have finished by then.
//
// With Gates set and o.Commands not running gate commands itself (GateRunner), Run starts a
// gatecmd.Executor with its own claimer, polling every o.PollInterval, that runs the queued
// gate commands while the run lasts; it is stopped and waited for before Run returns. An error
// of the executor interrupts the run, which then ends with that error.
//
// Run starts the queued agent commands whose jobs wait at Desk. When it ends it closes the desk
// and waits for the running attempts; commands still queued stay queued.
func (s *Scheduler) Run(ctx context.Context, o RunOptions) (RunResult, error) {
	desk := s.Desk
	if desk == nil {
		desk = agentcmd.NewDesk()
	}
	defer desk.Close(errRunEnded)
	if runsGates(o.Commands) {
		// The run's command executor runs the gate commands: it ends with the run.
		end := make(chan struct{})
		defer close(end)
		return s.run(pipeline.WithGateEnd(ctx, end), o, desk)
	}
	if s.Gates == nil {
		return s.run(ctx, o, desk)
	}
	d, err := s.Gates()
	if err != nil {
		return RunResult{}, fmt.Errorf("start the gate executor of the run: %w; check the config and run again", err)
	}
	poll := o.PollInterval
	if poll <= 0 {
		poll = DefaultPollInterval
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	execCtx, stopExec := context.WithCancel(ctx)
	defer stopExec()
	ex := &gatecmd.Executor{Deps: d, Claimer: store.NewClaimer("gate"), Poll: poll}
	exDone := make(chan error, 1)
	// The pipelines of the run wait for their gate commands on this executor: exEnd ends
	// their waits at once when it returns.
	exEnd := make(chan struct{})
	runCtx = pipeline.WithGateEnd(runCtx, exEnd)
	go func() {
		err := ex.Run(execCtx)
		close(exEnd)
		if err != nil {
			// No gate command runs any more: the tasks waiting for one would wait forever.
			cancelRun()
		}
		exDone <- err
	}()
	res, err := s.run(runCtx, o, desk)
	stopExec()
	if exErr := <-exDone; exErr != nil {
		return RunResult{}, errors.Join(exErr, err)
	}
	return res, err
}

// run is Run without the gate executor, starting the agent commands of desk.
func (s *Scheduler) run(ctx context.Context, o RunOptions, desk *agentcmd.Desk) (RunResult, error) {
	if s.MaxParallel < 1 {
		return RunResult{}, fmt.Errorf("max_parallel must be >= 1, got %d", s.MaxParallel)
	}
	if s.MaxInFlight != 0 && s.MaxInFlight < s.MaxParallel {
		return RunResult{}, fmt.Errorf("max_in_flight must be >= max_parallel (%d), got %d", s.MaxParallel, s.MaxInFlight)
	}
	s.liveInFlight, s.badLimits, s.batteryAgents, s.liveGates = 0, nil, 0, 0
	slots := newAgentSlots(s.MaxParallel)
	if s.Slots != nil {
		if s.Limits != nil {
			// A live max_parallel change resizes the shared slots; an earlier run may have
			// left them at another size.
			s.Slots.a.setMax(s.MaxParallel)
		} else if s.Slots.a.size() != s.MaxParallel {
			return RunResult{}, fmt.Errorf("the shared agent slots number %d but max_parallel is %d: make them with NewAgentSlots(%d)", s.Slots.a.size(), s.MaxParallel, s.MaxParallel)
		}
		slots = s.Slots.a
	}
	if o.PollInterval <= 0 {
		o.PollInterval = DefaultPollInterval
	}
	// Store writes must land even after ctx is cancelled.
	bg := onLoop(context.WithoutCancel(ctx), o.Commands)
	st := &runState{o: o, claimer: s.Claimer, running: map[string]store.Task{}, taskSlots: map[string]*taskSlot{}, keeper: map[int64]store.Command{}, keeperNotes: map[int64]string{}, gateSlots: map[int64]func() error{}, stuck: map[string]bool{},
		cancels: map[string]context.CancelFunc{}, reopened: map[string]string{}, rebase: map[string]bool{}, follow: map[string]string{}, depHeads: map[string][]depHead{}, stackedOn: map[string]string{}, deferred: map[string]string{},
		baseCheck: map[string]bool{}, ancestorHolds: map[string]string{}, upToDate: map[string]bool{}, done: make(chan finished), open: map[string]bool{}, results: map[string]Result{},
		started: map[string]bool{}, marked: map[string]bool{}, busy: map[string]bool{}, waits: map[string]store.Wait{}, doneBefore: map[string]bool{}, slots: slots,
		limits: map[string]*limitHit{}, auth: map[string]bool{},
		desk: desk, agents: map[int64]store.Command{}, agentClaimer: store.NewClaimer("agent")}
	if st.claimer.Owner == "" {
		st.claimer = store.NewClaimer("run")
	}
	if o.Goal != "" {
		st.scope = map[string]bool{}
		for _, g := range append([]string{o.Goal}, o.Goals...) {
			if st.scope[g] {
				continue
			}
			if err := s.checkGoal(bg, g); err != nil {
				return RunResult{}, err
			}
			st.scope[g] = true
			st.take(g)
		}
		// Only flaky-fix goals approved automatically while this run lasts are taken.
		ev, ok, err := s.Store.LatestEvent(bg, "flaky-fix-auto-approved")
		if err != nil {
			return RunResult{}, fmt.Errorf("%w; run `mill run %s` again", err, o.Goal)
		}
		if ok {
			st.flakySeq = ev.Seq
		}
	}
	if o.Task != "" {
		if _, err := s.Store.GetTask(bg, o.Task); err != nil {
			return RunResult{}, fmt.Errorf("task %s: %w; list tasks with `mill status`", o.Task, err)
		}
	}
	if o.RetryBlocked && (o.Goal != "" || o.Task == "") {
		goals, err := s.retryGoalIDs(bg, o.Goal)
		if err != nil {
			return RunResult{}, err
		}
		for _, g := range goals {
			if _, err := s.retryGoal(bg, st, g, nil); err != nil {
				return RunResult{}, err
			}
		}
	}

	var loopErr error
	for {
		waiting := false
		// A limited or logged-out runner holds only the tasks whose next agent runs on it:
		// the others keep starting.
		if loopErr == nil && ctx.Err() == nil {
			// Goals joined to the run and retry requests are applied before the poll, so
			// the tasks they bring start in it.
			if err := s.takeKeeperHostFailures(bg, st); err != nil {
				loopErr = err
			} else if err := s.takeGoals(bg, st); err != nil {
				loopErr = err
			} else if err := s.takeFlakyFixGoals(bg, st); err != nil {
				loopErr = err
			} else if err := s.takeRetryRequests(bg, st); err != nil {
				loopErr = err
			} else {
				w, err := s.poll(ctx, bg, st)
				waiting = w
				if err != nil {
					loopErr = err
				} else if err := s.endIdleGoals(ctx, bg, st, w); err != nil {
					loopErr = err
				}
			}
		}
		if st.active() == 0 {
			if st.host != nil && loopErr == nil && ctx.Err() == nil {
				// Held until the host works: check it again each poll interval.
				if err := s.sleep(ctx, o.PollInterval); err != nil {
					break
				}
				if err := s.probeHost(ctx, bg, st); err != nil {
					loopErr = err
				}
				continue
			}
			if st.unreach != nil && loopErr == nil && ctx.Err() == nil {
				if !st.probing() {
					break
				}
				// Held until the API and origin can be reached: ask again each poll interval.
				if err := s.sleep(ctx, o.PollInterval); err != nil {
					break
				}
				if err := s.probeReach(ctx, bg, st); err != nil {
					loopErr = err
				}
				continue
			}
			if len(st.limits) > 0 && o.WaitOnLimit && loopErr == nil && ctx.Err() == nil {
				if name, ok := s.nextReset(st); ok {
					if err := s.waitForLimit(ctx, bg, st, name); err != nil {
						if ctx.Err() == nil {
							loopErr = err
						}
						break
					}
					continue
				}
			}
			if st.holding() {
				break
			}
			if loopErr != nil || ctx.Err() != nil || !waiting {
				break
			}
			// Tasks wait on a claim held by another command: look again after the interval, or
			// when the desk has a new job. Nothing is active, so nothing finishes.
			s.waitOrPoll(ctx, nil, nil, desk.Wake(), o.PollInterval)
			if ctx.Err() != nil {
				break
			}
			continue
		}
		var f finished
		if loopErr == nil && ctx.Err() == nil && (st.inFlight() < s.maxInFlight() || s.Limits != nil || st.slotFreedNotWaiting() || st.agentsWaiting) {
			// There is room: new work found by the next poll could start before a task ends, or
			// once a task enters its gate and frees an agent slot. With live limits the run
			// polls even when full: a raised limit makes room. So it does while a running task
			// gave back its agent slot and was not yet seen waiting for a gate: once it is, it no
			// longer counts in flight. And so it does while an agent command waits: one of a task
			// in flight needs no room, and its budget or the load hold may end at any time.
			var ok bool
			if f, ok = s.waitOrPoll(ctx, st.done, st.slots.wake, desk.Wake(), o.PollInterval); !ok {
				if err := s.probeReach(ctx, bg, st); err != nil {
					loopErr = err
				} else if err := s.probeHost(ctx, bg, st); err != nil {
					loopErr = err
				}
				continue
			}
		} else if loopErr == nil && ctx.Err() == nil {
			// Full: wait for a task to end, or for one to give back its agent slot, which it
			// does on its way to waiting for a gate; the loop then polls until it sees that.
			var ok bool
			if f, ok = st.waitFull(); !ok {
				continue
			}
		} else {
			// Nothing starts any more: tasks waiting for a queued attempt must not wait for it.
			desk.Close(cmp.Or(loopErr, ctx.Err()))
			f = <-st.done
		}
		if err := s.finish(bg, st, f); err != nil {
			loopErr = errors.Join(loopErr, err)
		}
	}
	// Items still waiting for a slot or for room never started: they go back to the queue, so
	// the next claim of this or another process takes them up.
	for _, w := range st.keeperWait {
		if err := s.Store.RequeueCommand(bg, w.ID); err != nil {
			loopErr = errors.Join(loopErr, err)
			continue
		}
		s.logf("%s: keeper %s did not start: %s; it is queued again", w.TaskID, w.Kind, didNotStart(w))
	}
	st.keeperWait = nil
	clear(st.keeperNotes)
	// The run ends: it holds nothing any more.
	if err := s.endUnreachHold(bg, st); err != nil {
		loopErr = errors.Join(loopErr, err)
	}
	if err := s.endHostHold(bg, st); err != nil {
		loopErr = errors.Join(loopErr, err)
	}
	// Nothing starts any more: no task waits for this run.
	if err := s.clearWaits(bg, st); err != nil {
		loopErr = errors.Join(loopErr, err)
	}
	if loopErr != nil {
		return RunResult{}, loopErr
	}

	for _, g := range st.order {
		if st.open[g] {
			if err := s.endGoal(ctx, bg, st, g); err != nil {
				return RunResult{}, err
			}
		}
	}
	var out RunResult
	for _, g := range st.order {
		res := st.results[g]
		// A goal ended blocked may have been unblocked and settled since by the store, when
		// keeper work gave its last blocked task a settled status back: it ends done.
		if res.Status == store.GoalBlocked {
			goal, err := s.Store.GetGoal(bg, g)
			if err != nil {
				return RunResult{}, err
			}
			tasks, err := s.Store.GoalTasks(bg, g)
			if err != nil {
				return RunResult{}, err
			}
			allSettled := len(tasks) > 0
			for _, t := range tasks {
				if !settled(t.Status) {
					allSettled = false
				}
			}
			if goal.Status == store.GoalDone && allSettled {
				res.Status, res.Reason = store.GoalDone, ""
				st.results[g] = res
				s.logf("goal %s: %s", g, res.Status)
			}
		}
		out.Goals = append(out.Goals, res)
	}
	for _, id := range st.singles {
		if ctx.Err() != nil {
			t, err := s.Store.GetTask(bg, id)
			if err != nil {
				return RunResult{}, err
			}
			// Interrupted and rate-limited single tasks continue with the next run, like goal tasks.
			if t.Status == store.TaskBlocked && (t.Reason == ReasonInterrupted || st.limited(id)) {
				if err := s.Store.SetTaskStatus(bg, id, store.TaskPending, "", ReasonInterrupted); err != nil {
					return RunResult{}, err
				}
			}
		}
		t, err := s.Store.GetTask(bg, id)
		if err != nil {
			return RunResult{}, err
		}
		out.Tasks = append(out.Tasks, TaskResult{TaskID: id, Status: t.Status, Reason: t.Reason})
	}
	if len(st.auth) > 0 {
		return out, &AuthError{Runner: strings.Join(st.authRunners(), ", "), Goal: o.Goal}
	}
	return out, nil
}

// nextReset names the limited runner whose usage limit resets first, among those not logged
// out (a logged-out runner starts nothing after its reset either). ok is false when none.
func (s *Scheduler) nextReset(st *runState) (name string, ok bool) {
	var first time.Time
	for _, n := range st.limitedRunners() {
		if st.auth[n] || st.auth[""] {
			continue
		}
		r := s.limitResume(st.limits[n])
		if !ok || r.Before(first) {
			name, first, ok = n, r, true
		}
	}
	return name, ok
}

// limitResume is when the tasks of a limited runner may run again.
func (s *Scheduler) limitResume(h *limitHit) time.Time {
	resume := s.now().Add(LimitUnknownWait)
	if !h.resetsAt.IsZero() {
		resume = h.resetsAt.Add(LimitResetSlack)
	}
	return resume.Round(0) // wall clock only: the monotonic clock stops during Mac sleep
}

// waitForLimit waits for the usage limit of the named runner to reset (--wait-on-limit), then
// sets its rate-limited tasks back to pending and releases the runner. A task that is no longer
// blocked by the limit (dropped or changed by another command meanwhile) is left as it is.
func (s *Scheduler) waitForLimit(ctx, bg context.Context, st *runState, name string) error {
	h := st.limits[name]
	now := s.now()
	resume := s.limitResume(h)
	prefix := ""
	if st.o.Goal != "" {
		prefix = "goal " + st.o.Goal + ": "
	}
	which := ""
	if name != "" {
		which = " the tasks on " + name
	}
	s.logf("%susage limit reached; waiting until %s to resume%s (Ctrl-C stops)", prefix, pipeline.FormatResetTime(resume, now), which)
	if err := s.waitUntilWallClock(ctx, resume); err != nil {
		return err
	}
	for _, id := range h.ids {
		t, err := s.Store.GetTask(bg, id)
		if err != nil {
			return fmt.Errorf("read %s after the usage limit reset: %w", id, err)
		}
		if why, ok := h.reasons[id]; t.Status != store.TaskBlocked || (ok && why != "" && t.Reason != why) {
			s.logf("%s: not resumed after the usage limit reset: it is %s now", id, t.Status)
			continue
		}
		if err := s.Store.SetTaskStatus(bg, id, store.TaskPending, "", ReasonLimitReset); err != nil {
			return err
		}
		s.logf("%s: back to pending (%s)", id, ReasonLimitReset)
	}
	delete(st.limits, name)
	return nil
}

// settled reports whether a task with status leaves its goal nothing to do: it is verified,
// published, landed or dropped. It is not for dependencies: dropped work cannot be built on.
func settled(status string) bool {
	return store.Done(status) || status == store.TaskDropped
}

func (s *Scheduler) checkGoal(ctx context.Context, goalID string) error {
	return CheckGoal(ctx, s.Store, goalID)
}

// CheckGoal refuses a goal that cannot run: a draft, a done goal with every task finished,
// or an unknown status.
func CheckGoal(ctx context.Context, s GoalReader, goalID string) error {
	g, err := s.GetGoal(ctx, goalID)
	if err != nil {
		return err
	}
	switch g.Status {
	case store.GoalApproved, store.GoalRunning, store.GoalBlocked:
	case store.GoalDraft:
		return fmt.Errorf("goal %s is a draft: review it with `mill plan show %s` and approve it with `mill plan approve %s` first", goalID, goalID, goalID)
	case store.GoalDone:
		// Safety net: a done goal with an unfinished task (sent back for changes) runs as approved.
		tasks, err := s.GoalTasks(ctx, goalID)
		if err != nil {
			return err
		}
		for _, t := range tasks {
			if !settled(t.Status) {
				return nil
			}
		}
		return fmt.Errorf("goal %s is already done: all its tasks are verified", goalID)
	default:
		return fmt.Errorf("goal %s has unknown status %q", goalID, g.Status)
	}
	return nil
}

// applyLimits reads Scheduler.Limits, when set, and applies them to the run's agent slots and
// in-flight bound. Limits that are not valid are printed once and the previous ones kept.
func (s *Scheduler) applyLimits(st *runState) {
	if s.Limits == nil {
		return
	}
	mp, mif, mpg := s.Limits()
	if mpg >= 1 {
		s.liveGates = mpg
	}
	s.batteryAgents = 0
	if s.BatteryAgents != nil {
		s.batteryAgents = s.BatteryAgents()
	}
	if mp < 1 || (mif != 0 && mif < mp) {
		if bad := [2]int{mp, mif}; s.badLimits == nil || *s.badLimits != bad {
			s.badLimits = &bad
			s.logf("config: max_parallel %d with max_in_flight %d is not valid (max_parallel >= 1, max_in_flight 0 or >= max_parallel); keeping max_parallel %d and max_in_flight %d", mp, mif, st.slots.size(), s.maxInFlight())
		}
		return
	}
	s.badLimits = nil
	if mif == 0 {
		mif = mp
	}
	s.liveInFlight = mif
	st.slots.setMax(mp)
}

// maxParallelGates is the number of gate slots gate commands share with every gate on the
// database: the live max_parallel_gates, else MaxParallelGates, else 1.
func (s *Scheduler) maxParallelGates() int {
	if s.liveGates > 0 {
		return s.liveGates
	}
	if s.MaxParallelGates > 0 {
		return s.MaxParallelGates
	}
	return 1
}

func (s *Scheduler) maxInFlight() int {
	if s.liveInFlight > 0 {
		return s.liveInFlight
	}
	if s.MaxInFlight > 0 {
		return s.MaxInFlight
	}
	return s.MaxParallel
}

// waitOrPoll waits for a task to finish, an agent slot to be released (wake), a signal of the
// desk or the poll interval, whichever comes first. ok is false when no task finished first.
func (s *Scheduler) waitOrPoll(ctx context.Context, done <-chan finished, wake, desk <-chan struct{}, d time.Duration) (finished, bool) {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	tick := make(chan struct{})
	go func() {
		s.sleep(sctx, d) // an error means ctx ended; either way the loop looks again
		close(tick)
	}()
	select {
	case f := <-done:
		cancel()
		<-tick // Sleep is never called twice at once
		return f, true
	case <-wake:
		cancel()
		<-tick
		return finished{}, false
	case <-desk:
		cancel()
		<-tick
		return finished{}, false
	case <-tick:
		return finished{}, false
	}
}

// finish records a task that ended and releases its claim.
func (s *Scheduler) finish(bg context.Context, st *runState, f finished) error {
	if f.agent != nil {
		return s.finishAgent(bg, st, *f.agent, f.err)
	}
	// The run that ended may have made its task done and it may be reopened before a poll
	// sees that: a remembered "never done" is read again.
	if !st.doneBefore[f.id] {
		delete(st.doneBefore, f.id)
	}
	if f.work != nil {
		if f.err != nil && !f.interrupted && errors.Is(f.err, host.ErrHost) && st.o.HostCheck != nil {
			return s.keeperHostFailed(bg, st, *f.work, f.err)
		}
		return s.finishCommand(bg, st, *f.work, f.outcome, f.resultRef, f.err, f.interrupted)
	}
	goalID := st.running[f.id].GoalID
	delete(st.running, f.id)
	delete(st.taskSlots, f.id)
	if cancel, ok := st.cancels[f.id]; ok {
		cancel()
		delete(st.cancels, f.id)
	}
	err := s.Store.ReleaseClaims(bg, st.claimer, []string{f.id})
	if f.err != nil {
		s.logf("%s: mill error: %v", f.id, f.err)
	}
	if f.out.AuthExpired {
		// The task's goroutine has already paused the slots; the run now only waits for the
		// tasks still running.
		if !st.auth[f.out.AuthRunner] {
			st.auth[f.out.AuthRunner] = true
			s.logf("%s runner: login rejected; starting no more agents on it, waiting for running tasks to finish", f.out.AuthRunner)
		}
	}
	if f.out.RateLimited {
		h := st.limits[f.out.LimitRunner]
		if h == nil {
			h = &limitHit{reasons: map[string]string{}}
			st.limits[f.out.LimitRunner] = h
		}
		h.ids = append(h.ids, f.id)
		h.reasons[f.id] = f.out.Reason
		if f.out.ResetsAt.After(h.resetsAt) {
			h.resetsAt = f.out.ResetsAt
		}
	}
	if f.out.Unreachable {
		if herr := s.holdUnreachable(bg, st, f.id, f.out.Reason); herr != nil {
			err = errors.Join(err, herr)
		}
	}
	// A host failure handled by Options.HostCheck: retried at once or held, as an unreachable
	// outcome is.
	hostHeld := f.out.HostFailed && st.o.HostCheck != nil
	if hostHeld {
		if herr := s.hostFailed(bg, st, f.id, f.out.Reason); herr != nil {
			err = errors.Join(err, herr)
		}
	}
	heads := st.depHeads[f.id]
	delete(st.depHeads, f.id)
	// A dependency reopened while the task ran did not stop it: a verified end is followed onto
	// the dependency's new head (resetReopenedVerified), a failed or blocked one is re-prepared
	// onto it before its next attempt (movedDep below).
	delete(st.reopened, f.id)
	if f.follow != "" && f.err != nil {
		// The follow failed in mill itself: the task gets an implementer attempt on the
		// dependency's new head instead.
		s.logf("%s: following the new head of %s failed; starting an implementer attempt instead", f.id, f.follow)
		return errors.Join(err, s.requeueReopened(bg, st, goalID, f.id, f.follow))
	}
	t, terr := s.Store.GetTask(bg, f.id)
	if f.follow != "" && terr == nil && t.Status == store.TaskVerified {
		// A follow that left the task verified on a branch that still does not contain the
		// dependency's head would be marked and followed again at the next poll, without end:
		// the task gets an implementer attempt on that head instead.
		has, herr := s.hasDepHead(bg, st.o.Options, f.id, f.follow)
		if herr != nil {
			return errors.Join(err, herr)
		}
		if !has {
			s.logf("%s: following the new head of %s left its branch without that head; starting an implementer attempt instead", f.id, f.follow)
			return errors.Join(err, s.requeueReopened(bg, st, goalID, f.id, f.follow))
		}
	}
	if terr == nil && (t.Status == store.TaskBlocked || t.Status == store.TaskFailed) && !f.out.RateLimited && !f.out.AuthExpired && !f.out.Unreachable && !hostHeld {
		// It may have ended on a dependency's old head (e.g. 'fails on the starting point too')
		// after that dependency was reopened: it restarts on the new head instead.
		dep, derr := s.movedDep(bg, heads)
		if derr != nil {
			return errors.Join(err, derr)
		}
		if dep != "" {
			return errors.Join(err, s.requeueReopened(bg, st, goalID, f.id, dep))
		}
	}
	if terr == nil && t.Status == store.TaskBlocked && f.err == nil && !f.out.RateLimited && !f.out.AuthExpired && !f.out.Unreachable && !hostHeld {
		// Its last attempt looped on files a verified sibling owns: depend on that sibling and
		// start again on its head, once (see loopRetry).
		retried, lerr := s.loopRetry(bg, st, f.id)
		if lerr != nil {
			return errors.Join(err, lerr)
		}
		if retried {
			return err
		}
	}
	// A run that reported a status left pending; if the task is pending now it was reopened
	// (e.g. by `mill review changes`) and may run again. A run that reported none and left
	// the task pending is stuck.
	if terr == nil && f.out.Stacked != "" && t.Status == store.TaskPending {
		// Stacked on a sibling: it starts again, rebased onto the sibling, once that is done.
		st.rebase[f.id] = true
		st.stackedOn[f.id] = f.out.Stacked
		sib, serr := s.Store.GetTask(bg, f.out.Stacked)
		switch {
		case serr != nil:
			err = errors.Join(err, serr)
		case store.Done(sib.Status):
			s.logf("%s: stacked on %s; rebasing onto it", f.id, f.out.Stacked)
		default:
			s.logf("%s: stacked on %s; it starts again once %s is verified", f.id, f.out.Stacked, f.out.Stacked)
		}
	} else if terr == nil && len(f.out.FixLanded) > 0 && t.Status == store.TaskPending {
		// Its flaky test is fixed on the base: it starts again, moved onto it (see flakyRetry).
		s.logf("%s: starting again on its current base", f.id)
	} else if terr == nil && t.Status == store.TaskPending && (f.out.Status == "" || f.out.Status == store.TaskPending) {
		st.stuck[f.id] = true
	}
	if terr != nil {
		err = errors.Join(err, terr)
	} else if (t.Status == store.TaskVerified || t.Status == store.TaskBlocked ||
		(t.Status == store.TaskPending && f.out.Status == store.TaskPending && f.out.Reason == t.Reason)) && f.err == nil {
		// The pipeline already logged "<task>: verified at <sha> (...)" or
		// "<task>: blocked: <reason> (task total ...)". A mill error was logged above.
	} else if t.Reason != "" {
		s.logf("%s: %s: %s", t.ID, t.Status, t.Reason)
	} else {
		s.logf("%s: %s", t.ID, t.Status)
	}
	return err
}

// poll reads the store and starts ready tasks in order while there is room: fewer than
// max_in_flight started and a free agent slot. waiting reports whether a ready task could not
// start yet: no room, its owns overlap a running task, or it is busy elsewhere.
func (s *Scheduler) poll(ctx, bg context.Context, st *runState) (waiting bool, err error) {
	if err := s.retryDeferredHeld(bg, st); err != nil {
		return false, err
	}
	sch, err := s.Store.ScheduleCandidates(bg)
	if err != nil {
		return false, err
	}
	// A task in phase PhaseGateWait waits (and does not count in inFlight) while its queued
	// gate command waits for a gate slot. Once that command runs (or is queued while a slot is
	// free) the task is in its gate, until it leaves the phase: it counts as a task running its
	// gate itself does, also while it reads the result of its ended command.
	cmds, err := s.Store.CommandQueue(bg)
	if err != nil {
		return false, fmt.Errorf("read the command queue: %w; check that the mill database is readable", err)
	}
	running := 0
	for _, c := range cmds {
		if c.Kind == store.CommandGate && c.TaskID != "" && c.State == store.CommandRunning {
			running++
		}
	}
	slotFree := running < s.maxParallelGates()
	gates := waits.GateStates(cmds)
	if st.inGate == nil {
		st.inGate = map[string]bool{}
	}
	st.gateWaiting = map[string]bool{}
	for _, t := range sch.Tasks {
		if t.Phase != store.PhaseGateWait {
			delete(st.inGate, t.ID)
		} else if waits.GatePhase(t.Phase, gates[t.ID]) == store.PhaseGate || (slotFree && gates[t.ID] == store.CommandQueued) {
			st.inGate[t.ID] = true
		}
		if (t.Phase == store.PhaseGateWait && !st.inGate[t.ID]) || t.Phase == store.PhaseLoadWait {
			st.gateWaiting[t.ID] = true
		}
	}
	s.applyLimits(st)
	if st.unreach == nil && st.host == nil {
		if err := s.startCommands(ctx, bg, st); err != nil {
			return false, err
		}
	}
	// Tasks in flight go on while the API or the host is held, so their attempts start too.
	if err := s.startAgents(ctx, bg, st); err != nil {
		return false, err
	}
	// A ci-fix item waiting for an agent slot takes the next one that frees: no task takes a
	// slot while it waits, also one released later in this poll.
	ciFirst, err := s.ciFixFirst(bg, st)
	if err != nil {
		return false, err
	}
	status := map[string]string{}
	for _, t := range sch.Tasks {
		status[t.ID] = t.Status
		if store.Done(t.Status) {
			delete(st.doneBefore, t.ID)
		}
	}
	goalStatus := map[string]string{}
	for _, g := range sch.Goals {
		goalStatus[g.ID] = g.Status
	}
	if err := s.noteReopened(bg, st, sch, status); err != nil {
		return false, err
	}
	if err := s.resetReopenedVerified(bg, st, sch, status); err != nil {
		return false, err
	}
	// loadAsked and loadHeld are the answer of Scheduler.LoadHold, asked once per poll and only
	// when a task could start.
	loadAsked, loadHeld := false, false
	// slotsFull is set once a ready task found no free agent slot. A slot released later in
	// this poll is left to the next one, so no later task takes it before that task.
	slotsFull := false
	// The goals blocked tasks are held for: their tasks start first, so a hold ends sooner.
	fixGoals := map[string]bool{}
	for _, t := range sch.Tasks {
		if t.Status != store.TaskBlocked {
			continue
		}
		_, goals, err := s.Store.FlakyHeldFor(bg, t.ID)
		if err != nil {
			return false, fmt.Errorf("read what task %s is held for: %w", t.ID, err)
		}
		for _, g := range goals {
			fixGoals[g] = true
		}
	}
	ordered, err := critPathOrder(sch, status, fixGoals)
	if err != nil {
		return false, err
	}
	base, err := s.readBase(bg, st)
	if err != nil {
		return false, err
	}
	for _, t := range ordered {
		if t.Status != store.TaskPending {
			delete(st.upToDate, t.ID)
			delete(st.ancestorHolds, t.ID)
			delete(st.waits, t.ID) // the status change cleared it
		}
		// A verified task marked to be followed starts as a pending one does, through FollowTask.
		followDep, follow := st.follow[t.ID]
		follow = follow && t.Status == store.TaskVerified
		if !st.selected(t) || (t.Status != store.TaskPending && !follow) {
			continue
		}
		if _, ok := st.running[t.ID]; ok || st.stuck[t.ID] {
			continue
		}
		dep, err := s.heldForAncestor(bg, st, t.ID, status)
		if err != nil {
			return waiting, err
		}
		if dep != "" {
			// The ancestor's new head moves the task's base too.
			delete(st.upToDate, t.ID)
			if err := s.setWait(bg, st, t, redoWait(dep)); err != nil {
				return waiting, err
			}
			continue
		}
		delete(st.ancestorHolds, t.ID)
		ready := !follow || st.followReady(sch.Deps[t.ID])
		for _, d := range sch.Deps[t.ID] {
			ds, ok := status[d]
			if !ok {
				dt, err := s.Store.GetTask(bg, d)
				if err != nil {
					return false, err
				}
				ds = dt.Status
				status[d] = ds
			}
			if store.Done(ds) {
				delete(st.doneBefore, d)
			} else {
				ready = false
			}
		}
		if !ready {
			// A dependency that is to change again moves the task's base too.
			delete(st.upToDate, t.ID)
			var w store.Wait
			if t.Status == store.TaskPending {
				dep, err := s.redoneDep(bg, st, sch.Deps[t.ID], status)
				if err != nil {
					return waiting, err
				}
				if dep != "" {
					w = redoWait(dep)
				}
			}
			if err := s.setWait(bg, st, t, w); err != nil {
				return waiting, err
			}
			continue
		}
		if st.host != nil {
			// The host does not work: nothing starts until it does.
			if err := s.setWait(bg, st, t, store.Wait{Kind: store.WaitHold, Ref: store.WaitHoldHost}); err != nil {
				return waiting, err
			}
			continue
		}
		if st.unreach != nil {
			// The API or origin cannot be reached: nothing starts until it can.
			if err := s.setWait(bg, st, t, store.Wait{Kind: store.WaitHold, Ref: store.WaitHoldReachable}); err != nil {
				return waiting, err
			}
			continue
		}
		if base != nil && !follow {
			// The base branch is red: a new attempt that its failures reach waits for green.
			if w := s.baseHeldWait(ctx, st, base, t); !w.IsZero() {
				waiting = true
				if err := s.setWait(bg, st, t, w); err != nil {
					return waiting, err
				}
				continue
			}
		}
		next, err := s.nextRunner(bg, st, t.ID)
		if err != nil {
			return waiting, err
		}
		if st.heldRunner(next) || st.slots.isPaused(next) {
			// Its next agent runs on a limited or logged-out runner.
			if err := s.setWait(bg, st, t, store.Wait{}); err != nil {
				return waiting, err
			}
			continue
		}
		var w store.Wait
		if glob, with := overlapsRunning(t, st.running); with != "" {
			w = store.Wait{Kind: store.WaitTask, Tasks: []string{with}, Detail: glob}
		} else if ciFirst != "" {
			w = store.Wait{Kind: store.WaitTask, Tasks: []string{ciFirst}, For: store.WaitForCIFix}
		} else if n := s.maxInFlight(); st.inFlight() >= n {
			w = store.Wait{Kind: store.WaitSlot, Ref: store.WaitSlotInFlight, Limit: n}
			if b := s.batteryAgents; b > 0 {
				w.Detail, w.Limit = store.WaitDetailBattery, b
			}
		}
		if !w.IsZero() {
			waiting = true
			if err := s.setWait(bg, st, t, w); err != nil {
				return waiting, err
			}
			continue
		}
		if !loadAsked {
			loadAsked, loadHeld = true, s.loadHeld(bg, &st.load)
		}
		if loadHeld || slotsFull || !st.slots.tryTake(next) {
			// A gate waits for the machine load, or no agent slot is free: look again later.
			waiting = true
			if !loadHeld && !st.slots.isPaused(next) {
				slotsFull = true
				w = store.Wait{Kind: store.WaitSlot, Ref: store.WaitSlotAgents, Limit: st.slots.size()}
			}
			if err := s.setWait(bg, st, t, w); err != nil {
				return waiting, err
			}
			continue
		}
		// It has a slot: nothing a wait names holds it any more.
		if err := s.setWait(bg, st, t, store.Wait{}); err != nil {
			st.slots.untake()
			return waiting, err
		}
		if sib := st.stackedOn[t.ID]; sib != "" && st.o.Reprepare == nil && !follow {
			st.slots.untake()
			reason := fmt.Sprintf("stacked on %s but it could not be rebased onto %s: no rebase is available in this run; run `mill task rebase %s`", sib, sib, t.ID)
			if err := s.Store.SetTaskStatus(bg, t.ID, store.TaskBlocked, store.PhasePrepare, reason); err != nil {
				return waiting, err
			}
			s.logf("%s: %s: %s", t.ID, store.TaskBlocked, reason)
			delete(st.rebase, t.ID)
			delete(st.stackedOn, t.ID)
			continue
		}
		from, wasDeferred := st.deferred[t.ID]
		wasBaseCheck := st.baseCheck[t.ID]
		// heldNow reports whether the step just run put the task on hold for an ancestor. It
		// restores the marks deleted before the step, so the step runs again after the hold.
		heldNow := func() bool {
			if st.ancestorHolds[t.ID] == "" {
				return false
			}
			if wasDeferred {
				st.deferred[t.ID] = from
			}
			if wasBaseCheck {
				st.baseCheck[t.ID] = true
			}
			// This poll's view of the ancestor may be stale and have skipped it as done: report
			// waiting so the goal is not ended on that view and the next poll starts the ancestor.
			waiting = true
			return true
		}
		// A followed task is moved by FollowTask itself: none of the pending moves applies.
		if wasDeferred && !follow {
			// Retried while a dependency was not finished: re-prepare it now that every
			// dependency is verified again, once, right before it starts.
			delete(st.deferred, t.ID)
			if err := s.reprepare(bg, st, t.ID, from); err != nil {
				st.slots.untake()
				return waiting, err
			}
			if heldNow() {
				st.slots.untake()
				continue
			}
			now, err := s.Store.GetTask(bg, t.ID)
			if err != nil {
				st.slots.untake()
				return waiting, err
			}
			if now.Status != store.TaskPending {
				st.slots.untake()
				delete(st.rebase, t.ID)
				continue
			}
		}
		if st.rebase[t.ID] && !follow {
			// Requeued for a reopened dependency: move it onto the dependency's new head first.
			// The mark stays until the task starts, so a dependency reopened again is caught too.
			if err := s.reprepare(bg, st, t.ID, ""); err != nil {
				st.slots.untake()
				return waiting, err
			}
			if heldNow() {
				st.slots.untake()
				continue
			}
			now, err := s.Store.GetTask(bg, t.ID)
			if err != nil {
				st.slots.untake()
				return waiting, err
			}
			if now.Status != store.TaskPending {
				st.slots.untake()
				delete(st.rebase, t.ID)
				continue
			}
		}
		if st.baseCheck[t.ID] && !follow {
			// Its last block was the gate failing on its starting point: start it only if the
			// base is no longer failing, so no implementer attempt is spent on a red base.
			delete(st.baseCheck, t.ID)
			started, err := s.checkBase(bg, st, t.ID)
			if err != nil {
				st.slots.untake()
				return waiting, err
			}
			if !started {
				st.slots.untake()
				if !heldNow() {
					delete(st.rebase, t.ID)
					delete(st.stackedOn, t.ID)
				}
				continue
			}
		}
		// claim claims the task; ok is false when it is busy, which is logged once.
		claim := func() (ok bool, err error) {
			err = s.Store.ClaimTasks(bg, st.claimer, []string{t.ID})
			var busy *store.BusyError
			if !errors.As(err, &busy) {
				return err == nil, err
			}
			waiting = true
			if !st.busy[t.ID] {
				st.busy[t.ID] = true
				s.logf("%s: busy (%s); starting it when it is free", t.ID, busy.Doing)
			}
			return false, nil
		}
		flaky := false
		if !st.upToDate[t.ID] && !follow {
			if flaky, err = s.flakyRetry(bg, st, t.ID); err != nil {
				st.slots.untake()
				return waiting, err
			}
		}
		if flaky {
			// Its last block was a flaky gate, which may be fixed on the base by now. It is
			// moved with its claim held: while it is busy (`mill task retry` may not have let
			// go of it yet) it waits instead.
			ok, err := claim()
			if err != nil {
				st.slots.untake()
				return waiting, err
			}
			if !ok {
				st.slots.untake()
				continue
			}
			started, err := s.bringUpToDate(bg, st, t.ID)
			if err != nil || !started {
				st.slots.untake()
				if rerr := s.Store.ReleaseClaims(bg, st.claimer, []string{t.ID}); rerr != nil || err != nil {
					return waiting, errors.Join(err, rerr)
				}
				if !heldNow() {
					delete(st.rebase, t.ID)
					delete(st.stackedOn, t.ID)
				}
				continue
			}
			st.upToDate[t.ID] = true
		}
		slot := &taskSlot{slots: st.slots, held: true}
		if s.LoadHold != nil {
			slot.hold = func(ctx context.Context) error { return s.waitLoadHold(ctx, &st.load, st.o.PollInterval) }
		}
		if ok, err := claim(); err != nil || !ok {
			st.slots.untake()
			if err != nil {
				return waiting, err
			}
			continue
		}
		delete(st.busy, t.ID)
		// A dependency may have been reopened since the store was read: start the task only
		// if every dependency is still finished now.
		ready, err = s.depsDone(bg, sch.Deps[t.ID])
		if err != nil || !ready {
			st.slots.untake()
			if rerr := s.Store.ReleaseClaims(bg, st.claimer, []string{t.ID}); rerr != nil || err != nil {
				return waiting, errors.Join(err, rerr)
			}
			// This poll's view of the dependency is stale and it skipped the dependency as
			// done: report waiting so the goal is not ended on that view (endIdleGoals reads
			// the store again) and the next poll starts the dependency.
			waiting = true
			continue
		}
		heads, err := s.depHeadsOf(bg, sch.Deps[t.ID])
		if err != nil {
			st.slots.untake()
			return waiting, errors.Join(err, s.Store.ReleaseClaims(bg, st.claimer, []string{t.ID}))
		}
		if t.GoalID != "" {
			st.take(t.GoalID)
			st.started[t.GoalID] = true
			if !st.marked[t.GoalID] {
				if goalStatus[t.GoalID] != store.GoalRunning {
					if err := s.Store.SetGoalStatus(bg, t.GoalID, store.GoalRunning, ""); err != nil {
						st.slots.untake()
						return waiting, errors.Join(err, s.Store.ReleaseClaims(bg, st.claimer, []string{t.ID}))
					}
				}
				st.marked[t.GoalID] = true
			}
		} else if !slices.Contains(st.singles, t.ID) {
			st.singles = append(st.singles, t.ID)
		}
		st.running[t.ID] = t
		st.taskSlots[t.ID] = slot
		delete(st.upToDate, t.ID)
		st.depHeads[t.ID] = heads
		delete(st.rebase, t.ID)
		delete(st.stackedOn, t.ID)
		delete(st.follow, t.ID)
		tctx, cancel := context.WithCancel(ctx)
		st.cancels[t.ID] = cancel
		run := s.RunTask
		if follow {
			run = s.FollowTask
			s.logf("%s: started: following the new head of %s", t.ID, followDep)
		} else {
			s.logf("%s: started", t.ID)
		}
		release := s.holdAwake(st.o.Options, t.ID)
		go func(id string) {
			rctx := pipeline.WithAgentSlot(tctx, slot)
			if st.o.BringUpToDate != nil {
				rctx = pipeline.WithFixMove(rctx)
			}
			out, err := run(rctx, id)
			if out.AuthExpired {
				// Before the slot is released, so no waiting task takes it for an agent.
				st.slots.pause(out.AuthRunner)
			}
			slot.ending.Store(true)
			slot.Release()
			// Before the run hears the task ended, so it never returns with the assertion held.
			release()
			f := finished{id: id, out: out, err: err}
			if follow {
				f.follow = followDep
			}
			st.done <- f
		}(t.ID)
	}
	return waiting, nil
}

// critPathOrder returns sch.Tasks in the order they are considered for starting: the longest
// chain of unfinished dependents within the task's goal first. Equal chains keep the order of
// sch.Tasks, so plan order, with single tasks after goal tasks. Tasks of the goals in fixGoals,
// the goals that blocked tasks are held for, come ahead of every other task; within each of the
// two groups the order is the one above. With no such goals the order is the one above alone.
func critPathOrder(sch store.Schedule, status map[string]string, fixGoals map[string]bool) ([]store.Task, error) {
	graphs := map[string]*graph.Graph{} // by goal id; "" holds the single tasks
	goalOf := map[string]string{}
	for _, t := range sch.Tasks {
		g := graphs[t.GoalID]
		if g == nil {
			g = &graph.Graph{}
			graphs[t.GoalID] = g
		}
		g.Nodes = append(g.Nodes, graph.Node{ID: t.ID})
		goalOf[t.ID] = t.GoalID
	}
	for _, t := range sch.Tasks {
		for _, d := range sch.Deps[t.ID] {
			if goal, ok := goalOf[d]; ok && goal == t.GoalID {
				graphs[goal].Edges = append(graphs[goal].Edges, graph.Edge{From: t.ID, To: d})
			}
		}
	}
	done := func(id string) bool { return store.Done(status[id]) }
	chain := map[string]int{}
	for goal, g := range graphs {
		c, err := graph.DependentChains(*g, done)
		if err != nil {
			return nil, fmt.Errorf("order the tasks of goal %q by dependency chain: %w; check the task dependencies in the mill database", goal, err)
		}
		maps.Copy(chain, c)
	}
	ordered := slices.Clone(sch.Tasks)
	slices.SortStableFunc(ordered, func(a, b store.Task) int {
		if fa, fb := fixGoals[a.GoalID], fixGoals[b.GoalID]; fa != fb {
			if fa {
				return -1
			}
			return 1
		}
		return chain[b.ID] - chain[a.ID]
	})
	return ordered, nil
}

// Slot classes of commands: what a command needs besides room in flight to start.
const (
	classAgent  = "agent"   // ci-fix: an agent slot under max_parallel
	classGate   = "gate"    // gate: a machine-wide gate slot under max_parallel_gates
	classNoSlot = "no-slot" // retry-held: nothing more
)

// commandClass returns the slot class of a command of kind.
func commandClass(kind string) string {
	switch kind {
	case store.CommandCIFix:
		return classAgent
	case store.CommandGate:
		return classGate
	}
	return classNoSlot
}

// commandRoom is what startCommands took for the command it claims next: an agent slot, a
// gate slot (gate, its release) or neither.
type commandRoom struct {
	agent bool
	gate  func() error
}

// give gives back what r holds; the agent slot when agent is set, the gate slot when gate is.
func (s *Scheduler) give(st *runState, r *commandRoom, agent, gate bool) error {
	if agent && r.agent {
		st.slots.untake()
		r.agent = false
	}
	if gate && r.gate != nil {
		rel := r.gate
		r.gate = nil
		if err := rel(); err != nil {
			return fmt.Errorf("release a gate slot taken for a command: %w", err)
		}
	}
	return nil
}

// startCommands is the command executor of the run. Each poll it starts every command it
// can, each on its own goroutine, and never waits for one to start another. A command needs
// room in flight (under max_in_flight; a gate command of a task the run has in flight needs
// none) and room in its slot class: a ci-fix command an agent slot, a gate command a gate
// slot (store.TryGateSlot under max_parallel_gates, with store.KeeperGatePriority for a
// verified or published task), a retry-held command nothing more.
//
// Commands claimed earlier and still waiting for room (st.keeperWait, running in the store
// under this run) start first, oldest first. Then, with a KindClaimer, the room of each class
// is taken and the claim is filtered to the kinds of the classes with room; what the claimed
// command does not need is given back at once. Without one, a command of any kind is claimed
// while there is room in flight and one whose class has no room waits in st.keeperWait. A
// started gate command keeps its gate slot until it has ended in the store. With a
// CommandTracker, commands are claimed unstarted, each waiting command's note says what it
// waits on, and each start is recorded right before its run begins.
func (s *Scheduler) startCommands(ctx context.Context, bg context.Context, st *runState) error {
	kw := st.o.Commands
	if kw == nil {
		return nil
	}
	tr, _ := kw.(CommandTracker)
	waiting := st.keeperWait
	st.keeperWait = nil
	for i, w := range waiting {
		r, ok, err := s.takeRoom(bg, st, w)
		if err == nil && ok {
			delete(st.keeperNotes, w.ID)
			err = s.startKeeperItem(ctx, bg, st, w, r)
		} else if err == nil {
			st.keeperWait = append(st.keeperWait, w)
		}
		if err != nil {
			st.keeperWait = append(st.keeperWait, waiting[i+1:]...)
			return err
		}
	}
	kc, filtered := kw.(KindClaimer)
	for {
		var r commandRoom
		var kinds []string
		if filtered {
			var err error
			if kinds, err = s.roomByClass(bg, st, &r); err != nil {
				return err
			}
			if len(kinds) == 0 {
				break
			}
		} else if st.inFlight() >= s.maxInFlight() {
			break
		}
		var w store.Command
		var ok bool
		var err error
		switch {
		case filtered:
			w, ok, err = kc.ClaimKinds(bg, store.ClaimFilter{Kinds: kinds}, tr != nil)
		case tr != nil:
			w, ok, err = tr.ClaimPending(bg)
		default:
			w, ok, err = kw.Claim(bg)
		}
		if err != nil || !ok {
			gerr := s.give(st, &r, true, true)
			if err != nil {
				return errors.Join(fmt.Errorf("claim a command: %w", err), gerr)
			}
			if gerr != nil {
				return gerr
			}
			break
		}
		class := commandClass(w.Kind)
		if err := s.give(st, &r, class != classAgent, class != classGate); err != nil {
			return errors.Join(err, s.requeue(bg, w))
		}
		if !filtered || !st.fits(w, s.maxInFlight()) || (class == classAgent && !r.agent) || (class == classGate && r.gate == nil) {
			if err := s.give(st, &r, true, true); err != nil {
				return errors.Join(err, s.requeue(bg, w))
			}
			nr, ok, err := s.takeRoom(bg, st, w)
			if err != nil {
				return errors.Join(err, s.requeue(bg, w))
			}
			if !ok {
				st.keeperWait = append(st.keeperWait, w)
				s.logf("%s: keeper %s waits for %s (%s)", w.TaskID, w.Kind, didNotStartFor(w), w.Reason)
				continue
			}
			r = nr
		}
		if err := s.startKeeperItem(ctx, bg, st, w, r); err != nil {
			return err
		}
	}
	if tr == nil || len(st.keeperWait) == 0 {
		return nil
	}
	for _, w := range st.keeperWait {
		note := s.commandWaitNote(st, w)
		if st.keeperNotes[w.ID] == note {
			continue
		}
		if err := tr.Waiting(bg, w, note); err != nil {
			return fmt.Errorf("record what keeper %s on %s waits on: %w", w.Kind, w.TaskID, err)
		}
		st.keeperNotes[w.ID] = note
	}
	return nil
}

// requeue gives claimed command w back to the queue after its start failed.
func (s *Scheduler) requeue(bg context.Context, w store.Command) error {
	if err := s.Store.RequeueCommand(bg, w.ID); err != nil {
		return fmt.Errorf("queue keeper %s on %s again: %w", w.Kind, w.TaskID, err)
	}
	return nil
}

// fits reports whether claimed command w has room in flight under max, or needs none.
func (st *runState) fits(w store.Command, max int) bool {
	return st.inFlight() < max || st.ownGate(w) || headGate(w)
}

// takeRoom takes what claimed command w needs to start now: room in flight and the slot of
// its class. ok is false, with nothing taken, when it cannot start yet.
func (s *Scheduler) takeRoom(bg context.Context, st *runState, w store.Command) (commandRoom, bool, error) {
	if !st.fits(w, s.maxInFlight()) {
		return commandRoom{}, false, nil
	}
	switch commandClass(w.Kind) {
	case classAgent:
		if st.heldRunner("") || !st.slots.tryTake("") {
			return commandRoom{}, false, nil
		}
		return commandRoom{agent: true}, true, nil
	case classGate:
		pri, err := s.gatePriority(bg, w.TaskID)
		if err != nil {
			return commandRoom{}, false, err
		}
		rel, ok, err := s.Store.TryGateSlot(bg, store.GateHolder{TaskID: w.TaskID, PID: os.Getpid(), Priority: pri}, s.maxParallelGates())
		if err != nil || !ok {
			return commandRoom{}, false, err
		}
		return commandRoom{gate: rel}, true, nil
	}
	return commandRoom{}, true, nil
}

// roomByClass takes the room of each slot class into r and returns the kinds of the classes
// with room, for a filtered claim: ci-fix with an agent slot, gate with a gate slot (taken only
// while a gate command is queued, for the holder priority of the queued gate commands' tasks)
// and retry-held always; all of them only with room in flight, except that a
// gate command of a task the run has in flight, or of a head that is done (headGate), needs none.
func (s *Scheduler) roomByClass(bg context.Context, st *runState, r *commandRoom) ([]string, error) {
	var kinds []string
	room := st.inFlight() < s.maxInFlight()
	if room {
		if !st.heldRunner("") && st.slots.tryTake("") {
			r.agent = true
			kinds = append(kinds, store.CommandCIFix)
		}
		kinds = append(kinds, store.CommandRetryHeld)
	}
	ws, err := s.Store.CommandQueue(bg)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("read the command queue: %w", err), s.give(st, r, true, false))
	}
	var gateTask string
	found, pri := false, 0
	for _, w := range ws {
		if w.State != store.CommandQueued || w.Kind != store.CommandGate {
			continue
		}
		if !room && !st.ownGate(w) && !headGate(w) {
			continue
		}
		p, err := s.gatePriority(bg, w.TaskID)
		if err != nil {
			return nil, errors.Join(err, s.give(st, r, true, false))
		}
		if !found || p > pri {
			gateTask, pri, found = w.TaskID, p, true
		}
	}
	if !found {
		return kinds, nil
	}
	rel, ok, err := s.Store.TryGateSlot(bg, store.GateHolder{TaskID: gateTask, PID: os.Getpid(), Priority: pri}, s.maxParallelGates())
	if err != nil {
		return nil, errors.Join(fmt.Errorf("take a gate slot for a gate command: %w", err), s.give(st, r, true, false))
	}
	if ok {
		r.gate = rel
		kinds = append(kinds, store.CommandGate)
	}
	return kinds, nil
}

// gatePriority is the gate slot priority of a gate command on taskID: store.KeeperGatePriority
// when the task is verified or published, 0 otherwise and for a repository command.
func (s *Scheduler) gatePriority(bg context.Context, taskID string) (int, error) {
	if taskID == "" {
		return 0, nil
	}
	t, err := s.Store.GetTask(bg, taskID)
	if err != nil {
		return 0, fmt.Errorf("read task %s of a gate command: %w", taskID, err)
	}
	switch t.Status {
	case store.TaskVerified, store.TaskPublished, store.TaskCIGreen, store.TaskCIRed:
		return store.KeeperGatePriority, nil
	}
	return 0, nil
}

// didNotStartFor names what claimed command w waits for.
func didNotStartFor(w store.Command) string {
	switch commandClass(w.Kind) {
	case classAgent:
		return "a free agent slot"
	case classGate:
		return "a free gate slot"
	}
	return "room in flight"
}

// didNotStart says why a command still waiting when the run ends did not start.
func didNotStart(w store.Command) string {
	return "no " + strings.TrimPrefix(didNotStartFor(w), "a ") + " came free"
}

// commandWaitNote says what claimed command w waits on: a ci-fix command the agent slots
// (keeperWaitNote), another the room in flight or the gate slots.
func (s *Scheduler) commandWaitNote(st *runState, w store.Command) string {
	if commandClass(w.Kind) == classAgent {
		return st.keeperWaitNote()
	}
	if !st.fits(w, s.maxInFlight()) {
		return fmt.Sprintf("waiting for room in flight: max_in_flight %d is reached", s.maxInFlight())
	}
	return fmt.Sprintf("waiting for a gate slot: all %d are held", s.maxParallelGates())
}

// ciFixFirst returns the task of the ci-fix keeper item that takes the next free agent slot
// before any task starts: the oldest one claimed and waiting for a slot (st.keeperWait) or,
// while max_in_flight keeps startCommands from claiming, the oldest one queued in the store.
// It returns "" when there is none, or when no slot could start the item anyway: no keeper
// work starts in this poll, or its runner is limited, logged out or paused. Items that need
// no agent slot are left out.
func (s *Scheduler) ciFixFirst(bg context.Context, st *runState) (string, error) {
	if st.o.Commands == nil || st.unreach != nil || st.host != nil || st.heldRunner("") || st.slots.isPaused("") {
		return "", nil
	}
	for _, w := range st.keeperWait {
		if w.Kind == store.CommandCIFix {
			return w.TaskID, nil
		}
	}
	if st.inFlight() < s.maxInFlight() {
		// startCommands claimed every item it could: one still queued cannot be claimed.
		return "", nil
	}
	ws, err := s.Store.CommandQueue(bg)
	if err != nil {
		return "", fmt.Errorf("read the keeper work queue: %w", err)
	}
	for _, w := range ws {
		if w.State == store.CommandQueued && w.Kind == store.CommandCIFix {
			return w.TaskID, nil
		}
	}
	return "", nil
}

// keeperWaitNote says what keeps a claimed ci-fix item from an agent slot: the held runners
// when a runner is logged out or limited, otherwise the tasks and keeper items holding the
// slots (and how many are held outside this run).
func (st *runState) keeperWaitNote() string {
	const head = "waiting for an agent slot: "
	if st.heldRunner("") || st.slots.anyPaused() {
		var why []string
		if names := st.authRunners(); len(names) > 0 {
			why = append(why, runnerNames(names)+" logged out")
		}
		if names := st.limitedRunners(); len(names) > 0 {
			why = append(why, runnerNames(names)+" rate limited")
		}
		if len(why) == 0 {
			why = append(why, "agents are paused for an expired login")
		}
		return head + strings.Join(why, "; ")
	}
	var tasks []string
	for id := range st.running {
		if sl := st.taskSlots[id]; sl != nil && !sl.free.Load() {
			tasks = append(tasks, id)
		}
	}
	slices.Sort(tasks)
	var items []store.Command
	for _, w := range st.keeper {
		if w.Kind == store.CommandCIFix {
			items = append(items, w)
		}
	}
	slices.SortFunc(items, func(a, b store.Command) int { return cmp.Compare(a.ID, b.ID) })
	holders := tasks
	for _, id := range slices.Sorted(maps.Keys(st.agents)) {
		holders = append(holders, st.agents[id].TaskID)
	}
	for _, w := range items {
		holders = append(holders, "keeper "+w.Kind+" on "+w.TaskID)
	}
	if outside := st.slots.heldCount() - len(holders); outside > 0 {
		holders = append(holders, fmt.Sprintf("%d outside this run", outside))
	}
	if len(holders) == 0 {
		return head + "every slot is held"
	}
	return head + "held by " + strings.Join(holders, ", ")
}

// runnerNames names the runners for a waiting note: "runner a" or "runners a, b", "" read as
// every runner.
func runnerNames(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		if n == "" {
			n = "every runner"
		}
		out[i] = n
	}
	if len(out) == 1 && out[0] == "every runner" {
		return out[0]
	}
	if len(out) == 1 {
		return "runner " + out[0]
	}
	return "runners " + strings.Join(out, ", ")
}

// startKeeperItem starts command w in a goroutine, counted in flight unless it is a gate
// command of a task in flight; r is what it holds: an agent slot, released when its run
// returns, or a gate slot, released once it has ended in the store (endCommandSlots). It ends
// on st.done. With a CommandTracker its start is recorded first; when that fails the command
// is queued again, its slots given back and the error returned. A command-started event is
// appended for it.
func (s *Scheduler) startKeeperItem(ctx context.Context, bg context.Context, st *runState, w store.Command, r commandRoom) error {
	kw := st.o.Commands
	if tr, ok := kw.(CommandTracker); ok {
		if err := tr.Start(bg, w); err != nil {
			err = fmt.Errorf("start keeper %s on %s: %w", w.Kind, w.TaskID, err)
			if rerr := s.Store.RequeueCommand(bg, w.ID); rerr != nil {
				err = errors.Join(err, rerr)
			}
			return errors.Join(err, s.give(st, &r, true, true))
		}
	}
	if _, err := s.Store.AppendEvent(bg, "command-started", "", w.TaskID, map[string]string{
		"kind": w.Kind, "key": w.Key, "task": w.TaskID, "holder": w.Holder,
	}); err != nil {
		err = fmt.Errorf("record the start of keeper %s on %s: %w", w.Kind, w.TaskID, err)
		if rerr := s.Store.RequeueCommand(bg, w.ID); rerr != nil {
			err = errors.Join(err, rerr)
		}
		return errors.Join(err, s.give(st, &r, true, true))
	}
	st.keeper[w.ID] = w
	if r.gate != nil {
		st.gateSlots[w.ID] = r.gate
	}
	s.logf("%s: keeper %s started (%s)", w.TaskID, w.Kind, w.Reason)
	release := s.holdAwake(st.o.Options, w.TaskID+": keeper "+w.Kind)
	agent := r.agent
	go func() {
		outcome, ref, err := runCommandResult(ctx, kw, w)
		release()
		if agent {
			st.slots.release()
		}
		st.done <- finished{work: &w, outcome: outcome, resultRef: ref, err: err, interrupted: err != nil && ctx.Err() != nil}
	}()
	return nil
}

// endCommandSlots forgets running command w and releases the gate slot it holds, if any.
func (s *Scheduler) endCommandSlots(st *runState, w store.Command) error {
	delete(st.keeper, w.ID)
	rel := st.gateSlots[w.ID]
	delete(st.gateSlots, w.ID)
	if rel == nil {
		return nil
	}
	if err := rel(); err != nil {
		return fmt.Errorf("release the gate slot of keeper %s on %s: %w", w.Kind, w.TaskID, err)
	}
	return nil
}

// logReprepared logs where re-preparing held task t left it; rerr is Reprepare's error.
func (s *Scheduler) logReprepared(ctx context.Context, t store.Task, rerr error) error {
	id := t.ID
	now, err := s.Store.GetTask(ctx, id)
	if err != nil {
		return err
	}
	switch {
	case now.Status == store.TaskBlocked:
		s.logf("%s: %s: %s", id, store.TaskBlocked, now.Reason)
	case rerr != nil:
		s.logf("%s: %s again, but its retry failed: %v", id, now.Status, rerr)
	case publishBlocked(t):
		s.logf("%s: %s; retried without a new attempt", id, now.Status)
	default:
		s.logf("%s: %s again: its gate passed", id, now.Status)
	}
	return nil
}

// finishCommand records the end of a command: done when its run returned nil, with outcome
// and resultRef, failed with the error text otherwise. One whose run returned
// ErrCommandSkipped was skipped by its runner (store.SkipCommand); a runner that did not skip
// it gets it skipped here with the error text. A command whose run was interrupted stays
// running, so a later run recovers it once this process is gone. The command's gate slot is
// released after its end is recorded, and a command-ended event is appended.
func (s *Scheduler) finishCommand(bg context.Context, st *runState, w store.Command, done, resultRef string, runErr error, interrupted bool) error {
	if interrupted {
		s.logf("%s: keeper %s interrupted; a later run takes it up again", w.TaskID, w.Kind)
		return s.endCommandSlots(st, w)
	}
	state, outcome := store.CommandDone, done
	var err error
	switch {
	case errors.Is(runErr, ErrCommandSkipped):
		var cur store.Command
		if cur, err = s.Store.CommandByID(bg, w.ID); err == nil && cur.State == store.CommandRunning {
			err = s.Store.SkipCommand(bg, w.ID, runErr.Error(), s.now())
			cur.State, cur.Outcome, cur.ResultRef = store.CommandSkipped, runErr.Error(), ""
		}
		state, outcome, resultRef = cur.State, cur.Outcome, cur.ResultRef
	case runErr != nil:
		state, outcome, resultRef = store.CommandFailed, runErr.Error(), ""
		err = s.Store.FinishCommand(bg, w.ID, state, outcome, resultRef, s.now())
	default:
		err = s.Store.FinishCommand(bg, w.ID, state, outcome, resultRef, s.now())
	}
	if rerr := s.endCommandSlots(st, w); rerr != nil || err != nil {
		return errors.Join(err, rerr)
	}
	if _, err := s.Store.AppendEvent(bg, "command-ended", "", w.TaskID, map[string]string{
		"kind": w.Kind, "key": w.Key, "task": w.TaskID, "status": state, "outcome": outcome, "result_ref": resultRef,
	}); err != nil {
		return fmt.Errorf("record the end of keeper %s on %s: %w", w.Kind, w.TaskID, err)
	}
	switch state {
	case store.CommandSkipped:
		s.logf("%s: keeper %s skipped: %s", w.TaskID, w.Kind, outcome)
	case store.CommandFailed:
		s.logf("%s: keeper %s failed: %v", w.TaskID, w.Kind, runErr)
	default:
		s.logf("%s: keeper %s done", w.TaskID, w.Kind)
	}
	return nil
}

// noteReopened logs, once per running task, that one of its dependencies is no longer
// verified, published or landed in status (read by this poll; dependencies outside it are read
// from the store), as by a CI fix or a redo. The task is not interrupted: its attempt
// finishes, and finish and the next polls move it onto the dependency's new head.
func (s *Scheduler) noteReopened(bg context.Context, st *runState, sch store.Schedule, status map[string]string) error {
	listed := map[string]bool{}
	for _, t := range sch.Tasks {
		listed[t.ID] = true
	}
	for id := range st.running {
		if _, ok := st.reopened[id]; ok {
			continue
		}
		deps := sch.Deps[id]
		if !listed[id] {
			var err error
			if deps, err = s.Store.TaskDeps(bg, id); err != nil {
				return err
			}
		}
		for _, d := range deps {
			ds, ok := status[d]
			if !ok {
				dt, err := s.Store.GetTask(bg, d)
				if err != nil {
					return err
				}
				ds = dt.Status
				status[d] = ds
			}
			if store.Done(ds) {
				continue
			}
			st.reopened[id] = d
			s.logf("%s: dependency %s was reopened; %s finishes its attempt, then moves onto the new head", id, d, id)
			break
		}
	}
	return nil
}

// requeueReopened puts task id back to pending because its dependency dep was reopened,
// records the task-requeued event and marks it to be re-prepared onto dep's new head before
// it starts again.
func (s *Scheduler) requeueReopened(bg context.Context, st *runState, goalID, id, dep string) error {
	reason := "requeued: dependency " + dep + " was reopened"
	if err := s.Store.SetTaskStatusWithEvent(bg, id, store.TaskPending, "", reason,
		EventTaskRequeued, map[string]string{"dependency": dep}); err != nil {
		return err
	}
	st.rebase[id] = true
	s.logf("%s: %s: %s", id, store.TaskPending, reason)
	return nil
}

// depHeadsOf reads, from the store, the branch head of each of deps.
func (s *Scheduler) depHeadsOf(bg context.Context, deps []string) ([]depHead, error) {
	var out []depHead
	for _, d := range deps {
		br, err := s.Store.GetBranch(bg, d)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("dependency %s: read its branch: %w", d, err)
		}
		out = append(out, depHead{id: d, sha: br.HeadSHA})
	}
	return out, nil
}

// movedDep returns the first dependency in heads that is no longer verified, published or
// landed, or whose branch head in the store differs from the recorded one; "" when none.
// A landed dependency is not compared: its branch may have been cleaned up.
func (s *Scheduler) movedDep(bg context.Context, heads []depHead) (string, error) {
	for _, h := range heads {
		dt, err := s.Store.GetTask(bg, h.id)
		if err != nil {
			return "", err
		}
		if !store.Done(dt.Status) {
			return h.id, nil
		}
		if dt.Status == store.TaskLanded {
			continue
		}
		br, err := s.Store.GetBranch(bg, h.id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("dependency %s: read its branch: %w", h.id, err)
		}
		if br.HeadSHA != h.sha {
			return h.id, nil
		}
	}
	return "", nil
}

// resetReopenedVerified puts back to pending each verified task selected in this run one of
// whose dependencies is no longer verified, published or landed in status while the task's
// branch does not contain that dependency's current branch head, and marks it to be
// re-prepared before it starts again. Published and landed tasks are left alone.
//
// With Scheduler.FollowTask set, such a task stays verified and is marked to be followed
// instead (see markFollow), as is one whose dependency is verified or published again at a
// head the task's branch does not contain.
func (s *Scheduler) resetReopenedVerified(bg context.Context, st *runState, sch store.Schedule, status map[string]string) error {
	for _, t := range sch.Tasks {
		if t.Status != store.TaskVerified {
			delete(st.follow, t.ID)
		}
		if !st.selected(t) || t.Status != store.TaskVerified {
			continue
		}
		if _, ok := st.running[t.ID]; ok {
			continue
		}
		if s.FollowTask != nil {
			if err := s.markFollow(bg, st, t, sch.Deps[t.ID], status); err != nil {
				return err
			}
			continue
		}
		for _, d := range sch.Deps[t.ID] {
			ds, ok := status[d]
			if !ok {
				dt, err := s.Store.GetTask(bg, d)
				if err != nil {
					return err
				}
				ds = dt.Status
				status[d] = ds
			}
			if store.Done(ds) {
				continue
			}
			has, err := s.hasDepHead(bg, st.o.Options, t.ID, d)
			if err != nil {
				return err
			}
			if has {
				continue
			}
			s.logf("%s: dependency %s was reopened and its new head is not in %s's branch", t.ID, d, t.ID)
			if err := s.requeueReopened(bg, st, t.GoalID, t.ID, d); err != nil {
				return err
			}
			break
		}
	}
	return nil
}

// markFollow marks verified task t to be followed when one of deps got a new head its branch
// does not contain: a dependency no longer verified, published or landed, or one verified or
// published again at another head. A landed dependency is not compared: its branch may have
// been cleaned up. A task already marked is left as it is.
func (s *Scheduler) markFollow(bg context.Context, st *runState, t store.Task, deps []string, status map[string]string) error {
	if _, ok := st.follow[t.ID]; ok {
		return nil
	}
	for _, d := range deps {
		ds, ok := status[d]
		if !ok {
			dt, err := s.Store.GetTask(bg, d)
			if err != nil {
				return err
			}
			ds = dt.Status
			status[d] = ds
		}
		if ds == store.TaskLanded {
			continue
		}
		has, err := s.hasDepHead(bg, st.o.Options, t.ID, d)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		st.follow[t.ID] = d
		if store.Done(ds) {
			s.logf("%s: dependency %s has a new head that is not in %s's branch; following it", t.ID, d, t.ID)
		} else {
			s.logf("%s: dependency %s was reopened; following its new head once it is %s again", t.ID, d, store.TaskVerified)
		}
		return nil
	}
	return nil
}

// followReady reports whether a task marked to be followed may start: no dependency of it is
// running in this run or is itself marked to be followed, so dependencies are followed first.
func (st *runState) followReady(deps []string) bool {
	for _, d := range deps {
		if _, ok := st.running[d]; ok {
			return false
		}
		if _, ok := st.follow[d]; ok {
			return false
		}
	}
	return true
}

// hasDepHead reports whether task id's branch contains dependency dep's current branch head.
// Without a branch for either there is nothing to compare, and it reports true.
func (s *Scheduler) hasDepHead(bg context.Context, o Options, id, dep string) (bool, error) {
	br, err := s.Store.GetBranch(bg, id)
	if errors.Is(err, store.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	db, err := s.Store.GetBranch(bg, dep)
	if errors.Is(err, store.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	head, err := gitx.RevParse(bg, o.RepoDir, br.Name)
	if err != nil {
		return false, fmt.Errorf("task %s: branch %q: %w; restore the branch or drop the task", id, br.Name, err)
	}
	tip, err := gitx.RevParse(bg, o.RepoDir, db.Name)
	if err != nil {
		return false, fmt.Errorf("dependency %s: branch %q: %w; restore the branch or drop the task", dep, db.Name, err)
	}
	return gitx.IsAncestor(bg, o.RepoDir, tip, head)
}

// reprepare re-prepares task id, just put back to pending by --retry-blocked, when its
// starting point is stale (see stale), or always when a restack blocked it (restackFrom, the
// status it had then): Reprepare gets the task with RestackBlockedFrom set and gives it that
// status back. When re-preparing fails, or staleness cannot be decided, the task is blocked
// again with a reason saying what failed, so it never starts on a stale starting point. A task
// Reprepare left no longer pending (restored, or blocked with its own reason) is not started.
// While an ancestor of the task is being redone it is held instead of blocked (see
// holdForAncestor). A returned error means mill itself failed.
func (s *Scheduler) reprepare(bg context.Context, st *runState, id, restackFrom string) error {
	if st.o.Reprepare == nil {
		return nil
	}
	block := func(what string, cause error) error {
		reason := fmt.Sprintf("%s: %v", what, cause)
		if held, err := s.holdForAncestor(bg, st, id, reason); err != nil || held {
			return err
		}
		if err := s.Store.SetTaskStatus(bg, id, store.TaskBlocked, store.PhasePrepare, reason); err != nil {
			return err
		}
		s.logf("%s: %s: %s", id, store.TaskBlocked, reason)
		return nil
	}
	t, err := s.Store.GetTask(bg, id)
	if err != nil {
		return err
	}
	if restackFrom == "" {
		stale, err := s.stale(bg, st.o.Options, t)
		if err != nil {
			return block("checking whether its dependencies changed since preparation failed", err)
		}
		if !stale {
			return nil
		}
	}
	t.RestackBlockedFrom = restackFrom
	if err := s.Store.ClaimTasks(bg, st.claimer, []string{id}); err != nil {
		var busy *store.BusyError
		if errors.As(err, &busy) {
			return block("dependencies changed since preparation but the task could not be rebased", err)
		}
		return err
	}
	rerr := st.o.Reprepare(bg, t)
	if err := s.Store.ReleaseClaims(bg, st.claimer, []string{id}); err != nil {
		return err
	}
	now, err := s.Store.GetTask(bg, id)
	if err != nil {
		return err
	}
	if now.Status != store.TaskPending {
		if now.Status == store.TaskBlocked {
			s.logf("%s: %s: %s", id, store.TaskBlocked, now.Reason)
		} else {
			s.logf("%s: rebased onto its current base; %s again", id, now.Status)
		}
		return nil
	}
	if rerr != nil {
		return block("dependencies changed since preparation and rebasing onto them failed", rerr)
	}
	s.logf("%s: dependencies changed since preparation; rebased", id)
	return nil
}

// blockedOnBase reports whether task id's last block came from its gate failing on its
// starting point. It reads the task's events: the latest gate-base-failing event must be newer
// (by sequence number) than the latest task-status event setting the task running, i.e. no
// attempt has started since the gate found the base failing. The pipeline blocks the task in
// the same attempt right after appending that event. A task whose last block came from its
// gate environment missing a program (pipeline.EventGateEnvMissing, newer than the latest
// gate-base-failing event) is not: its own run re-runs the gate at its head first, whatever
// it was blocked by before, so every such task takes the same path.
func (s *Scheduler) blockedOnBase(bg context.Context, id string) (bool, error) {
	evs, err := s.Store.TaskEvents(bg, id)
	if err != nil {
		return false, fmt.Errorf("task %s: read its events: %w", id, err)
	}
	var baseSeq, envSeq, runSeq int64
	for _, e := range evs {
		switch e.Kind {
		case EventGateBaseFailing:
			baseSeq = e.Seq
		case pipeline.EventGateEnvMissing:
			envSeq = e.Seq
		case "task-status":
			var d struct {
				Status string `json:"status"`
			}
			if err := json.Unmarshal(e.Data, &d); err != nil {
				return false, fmt.Errorf("task %s: corrupt status event %d: %w; check the mill database", id, e.Seq, err)
			}
			if d.Status == store.TaskRunning {
				runSeq = e.Seq
			}
		}
	}
	return baseSeq > 0 && baseSeq > runSeq && baseSeq > envSeq, nil
}

// checkBase calls Options.BaseCheck for task id, retried after its gate failed on its
// starting point, and reports whether it may start. A reason or an error from BaseCheck blocks
// the task in phase gate, which is logged. A returned error means mill itself failed.
func (s *Scheduler) checkBase(bg context.Context, st *runState, id string) (bool, error) {
	t, err := s.Store.GetTask(bg, id)
	if err != nil {
		return false, err
	}
	reason, cerr := st.o.BaseCheck(bg, t)
	return s.retryChecked(bg, st, id, reason, "checking the base before the retry failed", cerr)
}

// flakyRetry reports whether task id, pending, is to be brought up to date before it starts
// because its last block came from a flaky gate.
func (s *Scheduler) flakyRetry(bg context.Context, st *runState, id string) (bool, error) {
	if st.o.BringUpToDate == nil || st.baseCheck[id] {
		return false, nil
	}
	return pipeline.FlakyBlockPending(bg, s.Store, id)
}

// bringUpToDate calls Options.BringUpToDate for task id, retried after a flaky gate, and
// reports whether it may start, as checkBase does.
func (s *Scheduler) bringUpToDate(bg context.Context, st *runState, id string) (bool, error) {
	t, err := s.Store.GetTask(bg, id)
	if err != nil {
		return false, err
	}
	reason, cerr := st.o.BringUpToDate(bg, t)
	return s.retryChecked(bg, st, id, reason, "bringing the task up to date before the retry failed", cerr)
}

// retryChecked blocks task id in phase gate and returns false when the check before its retry
// gave a reason, or failed with cerr (what says which check); otherwise the task may start.
// While an ancestor of the task is being redone it is held instead of blocked (see
// holdForAncestor), and retryChecked returns false too.
func (s *Scheduler) retryChecked(bg context.Context, st *runState, id, reason, what string, cerr error) (bool, error) {
	if cerr != nil {
		reason = fmt.Sprintf("%s: %v", what, cerr)
	}
	if reason == "" {
		return true, nil
	}
	if held, err := s.holdForAncestor(bg, st, id, reason); err != nil || held {
		return false, err
	}
	if err := s.Store.SetTaskStatus(bg, id, store.TaskBlocked, store.PhaseGate, reason); err != nil {
		return false, err
	}
	s.logf("%s: %s: %s", id, store.TaskBlocked, reason)
	return false, nil
}

// holdForAncestor puts pending task id on hold when a step before its start failed with why
// while an ancestor of it is being redone, and reports whether it did: the task stays pending
// with a wait naming the ancestor, and the step runs again once the ancestor is done.
func (s *Scheduler) holdForAncestor(bg context.Context, st *runState, id, why string) (bool, error) {
	dep, err := s.redoneAncestor(bg, id)
	if err != nil || dep == "" {
		return false, err
	}
	t, err := s.Store.GetTask(bg, id)
	if err != nil {
		return false, err
	}
	w := redoWait(dep)
	if err := s.setWait(bg, st, t, w); err != nil {
		return false, err
	}
	st.ancestorHolds[id] = dep
	s.logf("%s: %s (%s)", id, w.Text(), why)
	return true, nil
}

// redoneAncestor returns the nearest dependency of task id, direct or through finished
// dependencies, that is pending or running now; "" when none. One that is blocked, failed or
// dropped does not count, nor does anything behind it.
func (s *Scheduler) redoneAncestor(bg context.Context, id string) (string, error) {
	seen := map[string]bool{id: true}
	for next := []string{id}; len(next) > 0; next = next[1:] {
		deps, err := s.Store.TaskDeps(bg, next[0])
		if err != nil {
			return "", fmt.Errorf("task %s: read its dependencies: %w", next[0], err)
		}
		for _, d := range deps {
			if seen[d] {
				continue
			}
			seen[d] = true
			dt, err := s.Store.GetTask(bg, d)
			if err != nil {
				return "", fmt.Errorf("task %s: read its dependency: %w", next[0], err)
			}
			switch {
			case dt.Status == store.TaskPending || dt.Status == store.TaskRunning:
				return d, nil
			case store.Done(dt.Status):
				next = append(next, d)
			}
		}
	}
	return "", nil
}

// heldForAncestor returns the ancestor task id is on hold for while that is not done, "" when
// there is no hold or it is over. An ancestor missing in status is read from the store.
func (s *Scheduler) heldForAncestor(bg context.Context, st *runState, id string, status map[string]string) (string, error) {
	dep := st.ancestorHolds[id]
	if dep == "" {
		return "", nil
	}
	ds, ok := status[dep]
	if !ok {
		dt, err := s.Store.GetTask(bg, dep)
		if err != nil {
			return "", fmt.Errorf("task %s: read the dependency it waits for: %w", id, err)
		}
		ds = dt.Status
	}
	if store.Done(ds) {
		return "", nil
	}
	return dep, nil
}

// stale reports whether task t's branch no longer contains its starting point: a dependency's
// current branch head, or for a task without dependencies the tip of o.BaseBranch, is not an
// ancestor of the task's branch head. A landed dependency counts as the base tip (see
// landedTip); its own branch is not read, as it may have been cleaned up. A task without a
// branch, or with a dependency that is not verified, published or landed, is not stale (it is
// retried as before).
func (s *Scheduler) stale(bg context.Context, o Options, t store.Task) (bool, error) {
	br, err := s.Store.GetBranch(bg, t.ID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	head, err := gitx.RevParse(bg, o.RepoDir, br.Name)
	if err != nil {
		return false, fmt.Errorf("branch %q: %w", br.Name, err)
	}
	deps, err := s.Store.TaskDeps(bg, t.ID)
	if err != nil {
		return false, err
	}
	var tips []string
	if len(deps) == 0 {
		if o.BaseBranch == "" {
			return false, errors.New("no base branch is configured")
		}
		tip, err := gitx.RevParse(bg, o.RepoDir, o.BaseBranch)
		if err != nil {
			return false, fmt.Errorf("base branch %q: %w", o.BaseBranch, err)
		}
		tips = append(tips, tip)
	}
	landed := false
	for _, d := range deps {
		dt, err := s.Store.GetTask(bg, d)
		if err != nil {
			return false, err
		}
		if !store.Done(dt.Status) {
			return false, nil
		}
		if dt.Status == store.TaskLanded {
			landed = true
			continue
		}
		db, err := s.Store.GetBranch(bg, d)
		if err != nil {
			return false, fmt.Errorf("dependency %s is %s but has no branch: %w", d, dt.Status, err)
		}
		tip, err := gitx.RevParse(bg, o.RepoDir, db.Name)
		if err != nil {
			return false, fmt.Errorf("dependency branch %q: %w", db.Name, err)
		}
		tips = append(tips, tip)
	}
	if landed {
		tip, err := landedTip(bg, o)
		if err != nil {
			return false, err
		}
		tips = append(tips, tip)
	}
	for _, tip := range tips {
		ok, err := gitx.IsAncestor(bg, o.RepoDir, tip, head)
		if err != nil {
			return false, err
		}
		if !ok {
			return true, nil
		}
	}
	return false, nil
}

// landedTip returns the commit a landed dependency counts as: the tip of o.BaseBranch on
// o.Remote, or of the local o.BaseBranch when the repository has no such remote. It does not
// fetch.
func landedTip(ctx context.Context, o Options) (string, error) {
	if o.BaseBranch == "" {
		return "", errors.New("no base branch is configured")
	}
	ref := o.BaseBranch
	if o.Remote != "" {
		if _, err := gitx.RemoteURL(ctx, o.RepoDir, o.Remote); err == nil {
			ref = "refs/remotes/" + o.Remote + "/" + o.BaseBranch
		}
	}
	tip, err := gitx.RevParse(ctx, o.RepoDir, ref)
	if err != nil {
		return "", fmt.Errorf("base branch %q: %w", ref, err)
	}
	return tip, nil
}

// depOrder returns the ids of tasks in dependency order, parents before children, ties by id,
// and each task's dependencies. Dependencies outside tasks do not constrain the order; tasks
// caught in a dependency cycle come last, by id.
func (s *Scheduler) depOrder(bg context.Context, tasks []store.Task) ([]string, map[string][]string, error) {
	deps := map[string][]string{}
	in := map[string]bool{}
	for _, t := range tasks {
		in[t.ID] = true
	}
	indeg := map[string]int{}
	children := map[string][]string{}
	for _, t := range tasks {
		d, err := s.Store.TaskDeps(bg, t.ID)
		if err != nil {
			return nil, nil, err
		}
		deps[t.ID] = d
		indeg[t.ID] += 0
		for _, p := range d {
			if in[p] {
				indeg[t.ID]++
				children[p] = append(children[p], t.ID)
			}
		}
	}
	var ready, order []string
	for id, n := range indeg {
		if n == 0 {
			ready = append(ready, id)
		}
	}
	done := map[string]bool{}
	for len(ready) > 0 {
		slices.Sort(ready)
		id := ready[0]
		ready = ready[1:]
		order = append(order, id)
		done[id] = true
		for _, c := range children[id] {
			if indeg[c]--; indeg[c] == 0 {
				ready = append(ready, c)
			}
		}
	}
	var rest []string
	for id := range indeg {
		if !done[id] {
			rest = append(rest, id)
		}
	}
	slices.Sort(rest)
	return append(order, rest...), deps, nil
}

// depsDone reads each dependency's status from the store now and reports whether every one
// is verified, published or landed.
func (s *Scheduler) depsDone(bg context.Context, deps []string) (bool, error) {
	for _, d := range deps {
		dt, err := s.Store.GetTask(bg, d)
		if err != nil {
			return false, err
		}
		if !store.Done(dt.Status) {
			return false, nil
		}
	}
	return true, nil
}

// endIdleGoals ends each open goal that has nothing running and nothing more it can start.
// waiting is poll's report; a goal with a task waiting to start stays open.
func (s *Scheduler) endIdleGoals(ctx, bg context.Context, st *runState, waiting bool) error {
	busyGoal := map[string]bool{}
	for _, t := range st.running {
		busyGoal[t.GoalID] = true
	}
	for _, g := range st.order {
		if !st.open[g] || busyGoal[g] {
			continue
		}
		if st.probing() || st.host != nil {
			// A goal with work held until the API and origin can be reached, or until the
			// host works, stays open.
			held, err := s.goalHeldUnreachable(bg, st, g)
			if err != nil {
				return err
			}
			if held {
				continue
			}
		}
		if st.o.WaitOnLimit && len(st.limits) > 0 {
			// A goal with work held by a usage limit stays open for the wait.
			held, err := s.goalHeldByLimit(bg, st, g)
			if err != nil {
				return err
			}
			if held {
				continue
			}
		}
		if waiting {
			// A ready task that did not start keeps its goal open.
			idle, err := s.goalIdle(bg, st, g)
			if err != nil {
				return err
			}
			if !idle {
				continue
			}
		}
		if err := s.endGoal(ctx, bg, st, g); err != nil {
			return err
		}
	}
	return nil
}

// goalHeldByLimit reports whether the goal has a task that hit a usage limit or a pending task
// that may still run once the limits reset.
func (s *Scheduler) goalHeldByLimit(bg context.Context, st *runState, goalID string) (bool, error) {
	tasks, err := s.Store.GoalTasks(bg, goalID)
	if err != nil {
		return false, err
	}
	for _, t := range tasks {
		if st.selected(t) && (st.limited(t.ID) || (t.Status == store.TaskPending && !st.stuck[t.ID])) {
			return true, nil
		}
	}
	return false, nil
}

// goalHolds names the logged-out and the limited runners that hold the goal's tasks: a task
// paused for a runner's login, a task that hit a runner's limit, or a pending task whose next
// agent runs on a held runner (every held runner when that runner is unknown).
func (s *Scheduler) goalHolds(bg context.Context, st *runState, tasks []store.Task) (auth, limits []string, err error) {
	if !st.holding() {
		return nil, nil, nil
	}
	authSet, limitSet := map[string]bool{}, map[string]bool{}
	for _, t := range tasks {
		for name, h := range st.limits {
			if slices.Contains(h.ids, t.ID) {
				limitSet[name] = true
			}
		}
		if t.Status != store.TaskPending {
			continue
		}
		for name := range st.auth {
			if t.Reason == pipeline.AuthReason(name) {
				authSet[name] = true
			}
		}
		next, err := s.nextRunner(bg, st, t.ID)
		if err != nil {
			return nil, nil, err
		}
		for name := range st.auth {
			if next == "" || name == "" || name == next {
				authSet[name] = true
			}
		}
		for name := range st.limits {
			if next == "" || name == "" || name == next {
				limitSet[name] = true
			}
		}
	}
	for n := range authSet {
		auth = append(auth, n)
	}
	for n := range limitSet {
		limits = append(limits, n)
	}
	slices.Sort(auth)
	slices.Sort(limits)
	return auth, limits, nil
}

// goalIdle reports whether no selected task of the goal is ready to start.
func (s *Scheduler) goalIdle(bg context.Context, st *runState, goalID string) (bool, error) {
	tasks, err := s.Store.GoalTasks(bg, goalID)
	if err != nil {
		return false, err
	}
	status := map[string]string{}
	for _, t := range tasks {
		status[t.ID] = t.Status
	}
	for _, t := range tasks {
		_, follow := st.follow[t.ID]
		follow = follow && t.Status == store.TaskVerified
		if !st.selected(t) || (t.Status != store.TaskPending && !follow) || st.stuck[t.ID] {
			continue
		}
		dep, err := s.heldForAncestor(bg, st, t.ID, status)
		if err != nil {
			return false, err
		}
		if dep != "" {
			continue
		}
		deps, err := s.Store.TaskDeps(bg, t.ID)
		if err != nil {
			return false, err
		}
		ready := true
		for _, d := range deps {
			if !store.Done(status[d]) {
				ready = false
			}
		}
		if ready {
			return false, nil
		}
	}
	return true, nil
}

// endGoal sets an open goal done or blocked with the reason RunGoal has always given.
func (s *Scheduler) endGoal(ctx, bg context.Context, st *runState, goalID string) error {
	tasks, err := s.Store.GoalTasks(bg, goalID)
	if err != nil {
		return err
	}
	res := Result{GoalID: goalID, Started: st.started[goalID]}
	allDone := true
	for _, t := range tasks {
		if !settled(t.Status) {
			allDone = false
		}
	}
	authHeld, limitHeld, err := s.goalHolds(bg, st, tasks)
	if err != nil {
		return err
	}
	switch {
	case allDone:
		res.Status = store.GoalDone
	case len(authHeld) > 0:
		res.Status, res.Reason = store.GoalBlocked, pipeline.AuthReason(strings.Join(authHeld, ", "))
	case ctx.Err() != nil:
		if _, err := s.Store.ResetGoalTasks(bg, goalID, []string{store.TaskBlocked}, ReasonInterrupted, ReasonInterrupted); err != nil {
			return err
		}
		// Rate-limited tasks continue with the next run, like interrupted ones.
		for _, t := range tasks {
			if !st.limited(t.ID) {
				continue
			}
			if err := s.Store.SetTaskStatus(bg, t.ID, store.TaskPending, "", ReasonInterrupted); err != nil {
				return err
			}
		}
		res.Status, res.Reason = store.GoalBlocked, InterruptedReason(goalID)
	case len(limitHeld) > 0:
		var l limitHit
		for _, name := range limitHeld {
			h := st.limits[name]
			l.ids = append(l.ids, h.ids...)
			if h.resetsAt.After(l.resetsAt) {
				l.resetsAt = h.resetsAt
			}
		}
		res.Status, res.Reason = store.GoalBlocked, s.limitReason(goalID, l)
	default:
		reason, err := s.blockedReason(bg, tasks, st.stuck)
		if err != nil {
			return err
		}
		res.Status, res.Reason = store.GoalBlocked, reason
	}
	if err := s.Store.SetGoalStatus(bg, goalID, res.Status, res.Reason); err != nil {
		return err
	}
	if res.Reason != "" {
		s.logf("goal %s: %s: %s", goalID, res.Status, res.Reason)
	} else {
		s.logf("goal %s: %s", goalID, res.Status)
	}
	st.results[goalID] = res
	delete(st.open, goalID)
	delete(st.marked, goalID)
	return nil
}

// limitReason is the goal reason after tasks hit a runner's usage limit.
func (s *Scheduler) limitReason(goalID string, l limitHit) string {
	retry := fmt.Sprintf("`mill run %s --retry-blocked`", goalID)
	head := fmt.Sprintf("rate limited: %s hit the account's usage limit", strings.Join(l.ids, ", "))
	if l.resetsAt.IsZero() {
		return head + "; the reset time is unknown; run " + retry + " later"
	}
	return head + "; resets at " + pipeline.FormatResetTime(l.resetsAt, s.now()) + "; run " + retry + " after that"
}

// overlapsRunning returns the first of t's owns patterns that overlaps one of a running task,
// and that task's id; both are empty when none does. Running tasks are looked at in id order,
// so the answer stays the same while they run.
func overlapsRunning(t store.Task, running map[string]store.Task) (glob, with string) {
	for _, id := range slices.Sorted(maps.Keys(running)) {
		for _, x := range t.Owns {
			for _, y := range running[id].Owns {
				if plan.GlobsOverlap(x, y) {
					return x, id
				}
			}
		}
	}
	return "", ""
}

// redoWait is the wait of a task whose dependency dep was done before and is being redone.
func redoWait(dep string) store.Wait {
	return store.Wait{Kind: store.WaitParent, Tasks: []string{dep}, For: store.WaitForRedo}
}

// redoneDep returns the first of deps that is not done in status, not dropped, and was done
// before; "" when none.
func (s *Scheduler) redoneDep(bg context.Context, st *runState, deps []string, status map[string]string) (string, error) {
	for _, d := range deps {
		if store.Done(status[d]) || status[d] == store.TaskDropped {
			continue
		}
		was, ok := st.doneBefore[d]
		if !ok {
			var err error
			if was, err = s.wasDone(bg, d); err != nil {
				return "", err
			}
			st.doneBefore[d] = was
		}
		if was {
			return d, nil
		}
	}
	return "", nil
}

// wasDone reports whether a task-status event of task id records a status that is done.
func (s *Scheduler) wasDone(bg context.Context, id string) (bool, error) {
	evs, err := s.Store.TaskEvents(bg, id)
	if err != nil {
		return false, fmt.Errorf("read the events of dependency %s: %w; check that the mill database is readable", id, err)
	}
	for _, e := range evs {
		if e.Kind != "task-status" {
			continue
		}
		var d store.TaskStatusData
		if err := json.Unmarshal([]byte(e.Data), &d); err != nil {
			return false, fmt.Errorf("read a task-status event of dependency %s: %w; check the events table of the mill database", id, err)
		}
		if store.Done(d.Status) {
			return true, nil
		}
	}
	return false, nil
}

// setWait records why ready task t, as this poll read it, does not start; the zero wait clears
// what this run recorded. A wait that has not changed since an earlier poll causes no store
// call, unless the stored one was cleared meanwhile (a status change, another run's recovery).
func (s *Scheduler) setWait(bg context.Context, st *runState, t store.Task, w store.Wait) error {
	if st.waits[t.ID].Equal(w) && (w.IsZero() || t.Wait != nil) {
		return nil
	}
	if err := s.Store.SetWait(bg, t.ID, w); err != nil {
		return err
	}
	if w.IsZero() {
		delete(st.waits, t.ID)
	} else {
		st.waits[t.ID] = w
	}
	return nil
}

// releaseWaits clears the waits of kind and ref this run recorded, of any ref when ref is "",
// and reports whether there were any.
func (s *Scheduler) releaseWaits(bg context.Context, st *runState, kind, ref string) (bool, error) {
	released := false
	for _, id := range slices.Sorted(maps.Keys(st.waits)) {
		if w := st.waits[id]; w.Kind != kind || (ref != "" && w.Ref != ref) {
			continue
		}
		if err := s.Store.SetWait(bg, id, store.Wait{}); err != nil {
			return released, err
		}
		delete(st.waits, id)
		released = true
	}
	return released, nil
}

// clearWaits clears every wait this run recorded and did not clear yet. It tries each one,
// also after a failure.
func (s *Scheduler) clearWaits(bg context.Context, st *runState) error {
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(st.waits)) {
		if err := s.Store.SetWait(bg, id, store.Wait{}); err != nil {
			errs = append(errs, err)
			continue
		}
		delete(st.waits, id)
	}
	return errors.Join(errs...)
}

// blockedReason lists the tasks that stopped (blocked, failed or left in another state) and
// the pending tasks waiting on them. A pending task in stuck was still pending right after its
// own run in this run ended; it is reported as stuck.
func (s *Scheduler) blockedReason(ctx context.Context, tasks []store.Task, stuck map[string]bool) (string, error) {
	status := map[string]string{}
	for _, t := range tasks {
		status[t.ID] = t.Status
	}
	var stopped, waiting []string
	for _, t := range tasks {
		switch {
		case settled(t.Status):
		case t.Status == store.TaskPending:
			if stuck[t.ID] {
				stopped = append(stopped, t.ID+" stuck (it did not leave pending after running)")
				continue
			}
			deps, err := s.Store.TaskDeps(ctx, t.ID)
			if err != nil {
				return "", err
			}
			var needs []string
			for _, d := range deps {
				if !store.Done(status[d]) {
					needs = append(needs, d)
				}
			}
			item := t.ID
			if len(needs) > 0 {
				item += " (needs " + strings.Join(needs, ", ") + ")"
			}
			waiting = append(waiting, item)
		default:
			item := t.ID + " " + t.Status
			if t.Reason != "" {
				item += " (" + t.Reason + ")"
			}
			stopped = append(stopped, item)
		}
	}
	reason := strings.Join(stopped, "; ")
	if len(waiting) > 0 {
		if reason != "" {
			reason += "; "
		}
		reason += "waiting: " + strings.Join(waiting, ", ")
	}
	return reason, nil
}

// retryGoalIDs lists the goals a retry of goal covers: goal itself, or with goal "" every goal
// the scheduler runs (store.ScheduleCandidates).
func (s *Scheduler) retryGoalIDs(bg context.Context, goal string) ([]string, error) {
	if goal != "" {
		return []string{goal}, nil
	}
	sch, err := s.Store.ScheduleCandidates(bg)
	if err != nil {
		return nil, err
	}
	var goals []string
	for _, g := range sch.Goals {
		goals = append(goals, g.ID)
	}
	return goals, nil
}

// retryGoal puts every blocked or failed task of goal g back to pending (ReasonRetry), as
// --retry-blocked and a retry request do, and returns how many it put back. Parents go before
// children; a task whose dependency is not finished is re-prepared only right before it starts
// (st.deferred), the others at once; a task whose last block was its gate failing on its
// starting point gets a base check before it starts (st.baseCheck), and one whose last block
// was a flaky gate is moved only then (Options.BringUpToDate). A task held for a flaky gate or
// blocked by a failed publish (see keepsApproval) does not become pending: it stays blocked,
// with its approval, until it is re-prepared (reprepareHeld). The goal is taken up by the run
// when a task was retried; the count includes the held ones. When only is not nil, only the
// tasks it accepts are retried (a retry request for one task); the others are left as they are.
func (s *Scheduler) retryGoal(bg context.Context, st *runState, g string, only func(id string) bool) (int, error) {
	// A task a restack blocked loses that mark when it is put back to pending; keep it
	// for reprepare, which gives such a task its former status back.
	tasks, err := s.Store.GoalTasks(bg, g)
	if err != nil {
		return 0, err
	}
	restackFrom := map[string]string{}
	held := map[string]bool{}
	var retry []string
	for _, t := range tasks {
		if only != nil && !only(t.ID) {
			continue
		}
		if t.Status == store.TaskBlocked && t.RestackBlockedFrom != "" {
			restackFrom[t.ID] = t.RestackBlockedFrom
		}
		if held[t.ID], err = s.keepsApproval(bg, t); err != nil {
			return 0, err
		}
		if !held[t.ID] && (t.Status == store.TaskBlocked || t.Status == store.TaskFailed) {
			retry = append(retry, t.ID)
		}
	}
	ids, err := s.Store.RetryTasks(bg, retry, ReasonRetry)
	if err != nil {
		return 0, err
	}
	// Parents before children: a child whose dependency went back to pending too (or is
	// otherwise not finished) is re-prepared only once that dependency is verified again,
	// right before it starts (see poll).
	order, deps, err := s.depOrder(bg, tasks)
	if err != nil {
		return 0, err
	}
	reset := map[string]bool{}
	for _, id := range ids {
		reset[id] = true
	}
	n := len(ids)
	st.held = slices.DeleteFunc(st.held, func(id string) bool { return held[id] })
	for _, id := range order {
		if held[id] {
			n++
			ready, err := s.depsDone(bg, deps[id])
			if err != nil {
				return 0, err
			}
			if !ready {
				s.logf("%s: retried once its dependencies are verified", id)
				st.held = append(st.held, id)
				continue
			}
			if err := s.reprepareHeld(bg, st, id); err != nil {
				return 0, err
			}
			continue
		}
		if !reset[id] {
			continue
		}
		delete(st.stuck, id)
		delete(st.ancestorHolds, id)
		s.logf("%s: back to pending (%s)", id, ReasonRetry)
		if st.o.BaseCheck != nil {
			onBase, err := s.blockedOnBase(bg, id)
			if err != nil {
				return 0, err
			}
			if onBase {
				st.baseCheck[id] = true
			}
		}
		flaky, err := s.flakyRetry(bg, st, id)
		if err != nil {
			return 0, err
		}
		if flaky && restackFrom[id] == "" {
			continue // moved right before it starts, as after `mill task retry` (see poll)
		}
		ready, err := s.depsDone(bg, deps[id])
		if err != nil {
			return 0, err
		}
		if !ready {
			st.deferred[id] = restackFrom[id]
			continue
		}
		if err := s.reprepare(bg, st, id, restackFrom[id]); err != nil {
			return 0, err
		}
		if st.ancestorHolds[id] != "" {
			st.deferred[id] = restackFrom[id] // re-prepared again once the ancestor is done
		}
	}
	if n > 0 {
		st.take(g)
		st.started[g] = true
	}
	return n, nil
}

// publishBlocked reports whether t is blocked because publishing its approved attempt failed
// (store.BlockPublish).
func publishBlocked(t store.Task) bool {
	return t.Status == store.TaskBlocked && t.PublishBlocked > 0 && t.HeldBy == ""
}

// keepsApproval reports whether a retry of task t moves it and gives it its status back, with
// its approval, instead of running it again: t is blocked by a failed publish, or held for a
// flaky gate (claimwork.FlakyHeld).
func (s *Scheduler) keepsApproval(bg context.Context, t store.Task) (bool, error) {
	if publishBlocked(t) {
		return true, nil
	}
	if !claimwork.RestackBlocked(t) {
		return false, nil
	}
	br, err := s.Store.GetBranch(bg, t.ID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("task %s: read its branch: %w", t.ID, err)
	}
	return claimwork.FlakyHeld(t, br), nil
}

// retryDeferredHeld re-prepares the held tasks (st.held) whose dependencies are all finished
// now.
func (s *Scheduler) retryDeferredHeld(bg context.Context, st *runState) error {
	var left []string
	for _, id := range st.held {
		deps, err := s.Store.TaskDeps(bg, id)
		if err != nil {
			return err
		}
		ready, err := s.depsDone(bg, deps)
		if err != nil {
			return err
		}
		if !ready {
			left = append(left, id)
			continue
		}
		if err := s.reprepareHeld(bg, st, id); err != nil {
			return err
		}
	}
	st.held = left
	return nil
}

// reprepareHeld retries task id, which keeps its approval (see keepsApproval): with its claim
// held, Reprepare moves it onto its current base and gives it the status it had back, or
// publishes it when a failed publish blocked it, or leaves it blocked with the reason. A task
// that is busy, or no longer blocked that way, is left as it is. A returned error means mill
// itself failed. In a run whose RunOptions.Commands runs retry-held items (RetryHeldRunner)
// the task is not re-prepared here: a retry-held keeper work item is queued for it, so its
// moves, gates and publish run as keeper work next to the tasks the retry put back to pending.
func (s *Scheduler) reprepareHeld(bg context.Context, st *runState, id string) error {
	if st.o.Commands != nil && runsRetryHeld(st.o.Commands) {
		if _, _, err := s.Store.QueueCommand(bg, store.QueueSpec{Kind: store.CommandRetryHeld, TaskID: id, Reason: "retry: move and publish"}, s.now()); err != nil {
			return fmt.Errorf("task %s: queue its retry as keeper work: %w", id, err)
		}
		s.logf("%s: retry queued: moved and published by keeper work", id)
		return nil
	}
	if st.o.Reprepare == nil {
		s.logf("%s: still blocked: no rebase is available in this run; run `mill task retry %s`", id, id)
		return nil
	}
	if err := s.Store.ClaimTasks(bg, st.claimer, []string{id}); err != nil {
		var busy *store.BusyError
		if errors.As(err, &busy) {
			s.logf("%s: still blocked: busy (%s); run `mill task retry %s` when it is free", id, busy.Doing, id)
			return nil
		}
		return err
	}
	t, err := s.Store.GetTask(bg, id)
	held := false
	if err == nil {
		held, err = s.keepsApproval(bg, t)
	}
	var rerr error
	if held {
		rerr = st.o.Reprepare(bg, t)
	}
	if err := errors.Join(err, s.Store.ReleaseClaims(bg, st.claimer, []string{id})); err != nil {
		return err
	}
	if !held {
		return nil
	}
	return s.logReprepared(bg, t, rerr)
}

// takeGoals adds the goals RunOptions.TakeGoals returns to a goal-limited run's scope. A
// goal that fails CheckGoal is logged and skipped; one already in scope is left as it is.
func (s *Scheduler) takeGoals(bg context.Context, st *runState) error {
	if st.o.TakeGoals == nil || st.scope == nil || st.o.Task != "" {
		return nil
	}
	goals, err := st.o.TakeGoals(bg)
	if err != nil {
		return fmt.Errorf("take goals joined to the run: %w; run `mill run %s` again", err, st.o.Goal)
	}
	for _, g := range goals {
		if st.scope[g] {
			continue
		}
		if err := s.checkGoal(bg, g); err != nil {
			s.logf("goal %s: not taken into this run: %v", g, err)
			continue
		}
		st.scope[g] = true
		st.take(g)
		s.logf("goal %s: taken into this run", g)
	}
	return nil
}

// takeRetryRequests consumes the retry requests (store.RequestRetry) within the run's scope
// and applies each with retryGoal: a request for the run's goal, or, in a run of every goal,
// any request (goal "" covering every goal it runs). A request for one task (TaskID) is in
// scope when its goal is, and retries that task alone. A run limited to one task takes none. A
// requested goal that cannot run, or has no blocked or failed task left, and a requested task
// that is no longer blocked or failed, are logged and the request is consumed all the same.
func (s *Scheduler) takeRetryRequests(bg context.Context, st *runState) error {
	if st.o.Task != "" {
		return nil
	}
	reqs, err := s.Store.TakeRetryRequests(bg, func(r store.RetryRequest) bool {
		return st.inScope(r.GoalID)
	})
	if err != nil {
		return err
	}
	for _, r := range reqs {
		if r.TaskID != "" {
			if err := s.retryTaskRequest(bg, st, r); err != nil {
				return err
			}
			continue
		}
		goals, err := s.retryGoalIDs(bg, r.GoalID)
		if err != nil {
			return fmt.Errorf("apply retry request %d: %w; run `mill run --retry-blocked` again", r.ID, err)
		}
		n := 0
		for _, g := range goals {
			if err := s.checkGoal(bg, g); err != nil {
				s.logf("retry request for goal %s: not retried: %v", g, err)
				continue
			}
			k, err := s.retryGoal(bg, st, g, nil)
			if err != nil {
				return fmt.Errorf("apply retry request %d for goal %s: %w; run `mill run %s --retry-blocked` again", r.ID, g, err, g)
			}
			n += k
		}
		if n == 0 {
			what := "goal " + r.GoalID
			if r.GoalID == "" {
				what = "every goal"
			}
			s.logf("retry request for %s: no blocked or failed task left; nothing to retry", what)
		}
	}
	return nil
}

// retryTaskRequest applies retry request r for task r.TaskID with retryGoal limited to that
// task. A task that is no longer blocked or failed, or whose goal cannot run, is logged and
// left as it is.
func (s *Scheduler) retryTaskRequest(bg context.Context, st *runState, r store.RetryRequest) error {
	id := r.TaskID
	t, err := s.Store.GetTask(bg, id)
	if errors.Is(err, store.ErrNotFound) {
		s.logf("retry request for %s: the task no longer exists; nothing to retry", id)
		return nil
	}
	if err != nil {
		return fmt.Errorf("apply retry request %d for task %s: %w; run `mill task retry %s` again", r.ID, id, err, id)
	}
	if t.Status != store.TaskBlocked && t.Status != store.TaskFailed {
		s.logf("retry request for %s: it is %s; nothing to retry", id, t.Status)
		return nil
	}
	if err := s.checkGoal(bg, r.GoalID); err != nil {
		s.logf("retry request for %s: not retried: %v", id, err)
		return nil
	}
	n, err := s.retryGoal(bg, st, r.GoalID, func(tid string) bool { return tid == id })
	if err != nil {
		return fmt.Errorf("apply retry request %d for task %s: %w; run `mill task retry %s` again", r.ID, id, err, id)
	}
	if n == 0 {
		s.logf("retry request for %s: nothing to retry", id)
	}
	return nil
}
