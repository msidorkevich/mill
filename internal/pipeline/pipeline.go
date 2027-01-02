// Package pipeline runs one task: prepare a worktree, then implement → commit → gate →
// verify, retrying with findings until the task is verified, blocked or failed (TP1–TP6).
//
// Every state change goes through the store; agents never change task state themselves (P1).
package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/fanin"
	"github.com/msidorkevich/mill/internal/findingrepeat"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/price"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/skiptest"
	"github.com/msidorkevich/mill/internal/sleepwatch"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/sysload"
	"github.com/msidorkevich/mill/internal/wtsave"
)

// Tools each role may use.
var (
	ImplementerTools = []string{"Bash", "Read", "Edit", "Write", "Glob", "Grep"}
	VerifierTools    = []string{"Read", "Glob", "Grep"}
)

// Pipeline runs tasks for one repository.
type Pipeline struct {
	Store  *store.Store
	Runner runner.Runner
	Host   host.Host
	Cfg    config.Config
	// Config, when set, gives the current config (a run that reloads it while it runs). Run
	// asks for it as each task run starts and runs the whole task with that snapshot in Cfg
	// (budgets, model mapping, gate and verify settings, max_parallel_gates, gate_max_load and
	// the gate load wait), so a running task never sees a later change. NextRunner reads it
	// too. Nil runs with Cfg.
	Config func() config.Config
	Paths  project.Paths
	Home   string    // user home, for the default worktree root
	Out    io.Writer // progress lines; nil discards
	// Progress, when set, receives every progress line instead of Out: taskID is the task the
	// line is about and line the whole line, with its newline. Calls never overlap.
	Progress func(taskID, line string)
	// AgentEnvAllow are extra variables agents receive (e.g. runner.ClaudeEnvAllow).
	AgentEnvAllow []string
	// Now is the clock for durations in progress lines; defaults to time.Now.
	Now func() time.Time
	// Sleep detects that the machine slept during an agent run. An implementer or verifier
	// run that timed out or failed while the machine slept is transient: it counts as no
	// attempt. Nil means sleep is never detected.
	Sleep *sleepwatch.Watch
	// LiveUsageInterval is the minimum time between live usage writes for one attempt;
	// zero means DefaultLiveUsageInterval.
	LiveUsageInterval time.Duration
	// MaxParallelGates bounds the gates running at the same time across every mill process
	// on this database; zero means Cfg.MaxParallelGates (and 1 when that is unset too).
	// Agents are not limited by it.
	MaxParallelGates int
	// GateSlotPoll is how often a gate waiting for a slot checks again; zero means
	// DefaultGateSlotPoll.
	GateSlotPoll time.Duration
	// GateAwaitPoll is how often a task waiting for its queued gate command reads it again;
	// zero means gatecmd.DefaultAwaitPoll.
	GateAwaitPoll time.Duration
	// GateEnd, when set, is closed when the gate executor that runs the queued gate commands
	// has stopped: a task still waiting for its gate then fails at once. Nil never closes.
	GateEnd <-chan struct{}
	// GatePower, when set, gives the live battery limits of gates: maxGates (zero means no
	// cap) lowers max_parallel_gates for each gate that asks for a slot, and while hold is set
	// a gate that has not started waits, asking again every gateSlotPoll; reason says why.
	// Running gates go on.
	GatePower func() (maxGates int, hold bool, reason string)
	// BudgetPoll is how often a task waiting for budget that running attempts reserve checks
	// again; zero means DefaultBudgetPoll.
	BudgetPoll time.Duration
	// LoadProbe reads the machine's load for the gate load wait (gate_max_load) and the
	// load line of gate logs; nil means sysload.System().
	LoadProbe sysload.Probe
	// LoadPoll is how often a gate waiting for the load to drop reads it again; zero means
	// DefaultLoadPoll.
	LoadPoll time.Duration
	// RestackGate runs the gate of dependent t at br's head in phase, for pipeline p, when
	// the resolver changed t while restacking it onto its parent's new head; callers set it
	// to publish.RestackGate (package pipeline cannot import publish). A gate that passed
	// only on a re-run returns an error with a Hold method (publish.FlakyGateError). Nil
	// means a restack the resolver changed fails its check: the dependent is not counted
	// as checked.
	RestackGate func(ctx context.Context, p *Pipeline, t store.Task, br store.Branch, phase string) (gate.Result, error)
	// ReapGrace and ReapPoll time the killing of the processes an agent attempt left
	// running; zero means host.ReapGrace and host.ReapPoll.
	ReapGrace time.Duration
	ReapPoll  time.Duration
	reap      func(marker string, grace, poll time.Duration) ([]host.Leftover, error) // nil means host.ReapMarked
	// reapGroups kills the leftovers of the attempt with marker whose worker had pid rootPID
	// in the process groups sampled during it; nil means host.ReapAttemptGroups.
	reapGroups func(pgids []int, since time.Time, marker string, rootPID int, grace, poll time.Duration) ([]host.Leftover, error)
	// GroupSampleInterval is how often the process groups of an agent's descendants are
	// sampled during an attempt; zero means host.GroupSampleInterval.
	GroupSampleInterval time.Duration
	// onGroupSeen, when set, is called with each process group sampled during an attempt,
	// after it is recorded. Tests use it.
	onGroupSeen func(pgid int)
	// liveUsageAfter waits out the interval between live usage writes; nil means time.After.
	// Tests use it to drive the throttle without real time.
	liveUsageAfter func(d time.Duration) <-chan time.Time

	// A Pipeline may run several tasks from different goroutines: outMu keeps progress lines
	// whole. Git needs no lock here, since gitx locks the worktree administration, the fetches
	// and pushes of the repository, and each worktree.
	outMu sync.Mutex
	// parent is the pipeline a snapshot was made from: its outMu keeps the lines of every
	// snapshot whole.
	parent *Pipeline
}

// snapshot returns a copy of p that runs with cfg and no Config, writing its progress lines
// under p's lock. Every field but the lock is copied: add a field here when adding one to
// Pipeline.
func (p *Pipeline) snapshot(cfg config.Config) *Pipeline {
	root := p
	if p.parent != nil {
		root = p.parent
	}
	return &Pipeline{
		Store: p.Store, Runner: p.Runner, Host: p.Host, Cfg: cfg, Paths: p.Paths, Home: p.Home, Out: p.Out,
		Progress: p.Progress, AgentEnvAllow: p.AgentEnvAllow, Now: p.Now, LiveUsageInterval: p.LiveUsageInterval,
		MaxParallelGates: p.MaxParallelGates, GateSlotPoll: p.GateSlotPoll, GateAwaitPoll: p.GateAwaitPoll, GateEnd: p.GateEnd, GatePower: p.GatePower, BudgetPoll: p.BudgetPoll,
		LoadProbe: p.LoadProbe, LoadPoll: p.LoadPoll, RestackGate: p.RestackGate, ReapGrace: p.ReapGrace,
		ReapPoll: p.ReapPoll, reap: p.reap, reapGroups: p.reapGroups, GroupSampleInterval: p.GroupSampleInterval,
		onGroupSeen: p.onGroupSeen, liveUsageAfter: p.liveUsageAfter, Sleep: p.Sleep, parent: root,
	}
}

// Outcome is how a run ended.
type Outcome struct {
	Status   string       `json:"status"` // verified, blocked, failed
	Reason   string       `json:"reason,omitempty"`
	HeadSHA  string       `json:"head_sha,omitempty"`
	Attempts int          `json:"attempts"` // implement attempts made in this run
	Usage    budget.Usage `json:"usage"`    // total task usage, all runs
	// RateLimited is true when an agent run hit the account's usage limit; the task is blocked.
	RateLimited bool `json:"rate_limited,omitempty"`
	// ResetsAt is when the usage limit resets, when RateLimited and known.
	ResetsAt time.Time `json:"resets_at,omitempty"`
	// LimitRunner names the runner that hit the usage limit, when RateLimited.
	LimitRunner string `json:"limit_runner,omitempty"`
	// Unreachable is true when an agent run could not reach the API; the task is blocked and
	// the attempt counts neither toward max_attempts nor toward model escalation.
	Unreachable bool `json:"unreachable,omitempty"`
	// HostFailed is true when an agent run or a git step failed because the host or the
	// machine did not work (a closed herdr pane, a user lookup that failed); the task is
	// blocked until the host works and the attempt is not counted.
	HostFailed bool `json:"host_failed,omitempty"`
	// clearGoal is the proposed goal whose landing clears a block held for a flaky check.
	clearGoal string
	// clearTask is the unlanded dependency whose landing clears a block on a starting point
	// that fails because of it.
	clearTask string
	// budgetRef is the task or goal whose budget blocked the task, as it did not cover the
	// next agent.
	budgetRef string
	// slept is true when the machine slept during the attempt that decided the outcome.
	slept bool
	// AuthExpired is true when an agent run ended because the runner's login expired; the
	// task is back to pending and the attempt does not count against max_attempts.
	AuthExpired bool `json:"auth_expired,omitempty"`
	// AuthRunner names the runner whose login expired, when AuthExpired.
	AuthRunner string `json:"auth_runner,omitempty"`
	// Stacked is the id of the sibling the task was stacked on: it became a dependency of the
	// task, which is back to pending, instead of the attempt counting as failed.
	Stacked string `json:"stacked,omitempty"`
	// FixLanded are the landed goals that fix the flaky tests of the task's gate and that its
	// branch lacks: the task is back to pending, to be moved onto its base and gated again.
	FixLanded []string `json:"fix_landed,omitempty"`
}

// ErrAgentsPaused is returned by an AgentSlot's Acquire once the run starts no more agents
// because a runner's login expired. The task then goes back to pending like one whose own
// login expired.
var ErrAgentsPaused = errors.New("agents are paused: a runner's login expired")

// AgentPauser is implemented by an AgentSlot that can stop the whole run from starting agents.
// The pipeline calls PauseAgents as soon as an agent reports an expired login.
type AgentPauser interface {
	PauseAgents()
}

// RunnerPauser is implemented by an AgentSlot that stops only the agents of one runner. The
// pipeline prefers it to AgentPauser and passes the runner whose login expired.
type RunnerPauser interface {
	PauseRunner(name string)
}

// RunnerSlot is implemented by an AgentSlot that knows which runner the next agent runs on:
// AcquireFor returns ErrAgentsPaused only when that runner is paused.
type RunnerSlot interface {
	AcquireFor(ctx context.Context, runnerName string) error
}

// acquire takes slot for the next agent, which runs role.
func (p *Pipeline) acquire(ctx context.Context, slot AgentSlot, role runner.Role) error {
	if rs, ok := slot.(RunnerSlot); ok {
		return rs.AcquireFor(ctx, p.runnerName(role))
	}
	return slot.Acquire(ctx)
}

// AuthReason is the reason of a task paused because the named runner's login expired.
func AuthReason(runnerName string) string {
	return "paused until the " + runnerName + " login is renewed"
}

// AgentSlot is a task's hold on one of the scheduler's agent slots (max_parallel). A task
// starts holding it; the pipeline releases it while the task waits for and runs its gate and
// acquires it again before the next agent phase. Acquire waits for a free slot or for ctx to
// end; both calls do nothing when the slot is already in that state.
type AgentSlot interface {
	Acquire(ctx context.Context) error
	Release()
}

type agentSlotKey struct{}

// WithAgentSlot returns ctx carrying the task's agent slot for Run.
func WithAgentSlot(ctx context.Context, slot AgentSlot) context.Context {
	return context.WithValue(ctx, agentSlotKey{}, slot)
}

// noSlot is the agent slot of a run without a scheduler: agents are not limited.
type noSlot struct{}

func (noSlot) Acquire(context.Context) error { return nil }
func (noSlot) Release()                      {}

// AgentSlotFrom returns the agent slot ctx carries; without one, a slot that never waits.
func AgentSlotFrom(ctx context.Context) AgentSlot {
	if s, ok := ctx.Value(agentSlotKey{}).(AgentSlot); ok {
		return s
	}
	return noSlot{}
}

// BranchName is the git branch for a task: mill/<goal>/<task> for a goal's task,
// mill/t/<id> for a single task.
func BranchName(taskID string) string {
	if goal, _ := store.SplitTaskID(taskID); goal != "" {
		return "mill/" + taskID
	}
	return "mill/t/" + taskID
}

// blockedError is returned by prepare when the task cannot start for a reason that is not a
// mill failure (an unverified dependency, a dependency conflict the resolver could not
// resolve); the run loop blocks it.
type blockedError struct{ reason string }

func (e *blockedError) Error() string { return e.reason }

// logf writes a progress line to Progress, or else to Out. Every progress line is about one
// task, which is its first argument and the line's first word.
func (p *Pipeline) logf(format string, a ...any) {
	if p.Out == nil && p.Progress == nil {
		return
	}
	line := fmt.Sprintf(format+"\n", a...)
	mu := &p.outMu
	if p.parent != nil {
		mu = &p.parent.outMu
	}
	mu.Lock()
	defer mu.Unlock()
	if p.Progress != nil {
		var taskID string
		if len(a) > 0 {
			taskID, _ = a[0].(string)
		}
		p.Progress(taskID, line)
		return
	}
	io.WriteString(p.Out, line)
}

func (p *Pipeline) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Run executes the task until it is verified, blocked or failed. The caller decides whether
// the task may run (status pending, or a retry). A returned error means mill itself failed;
// the task is then marked failed when possible.
func (p *Pipeline) Run(ctx context.Context, taskID string) (Outcome, error) {
	if p.Config != nil {
		return p.snapshot(p.Config()).Run(ctx, taskID)
	}
	t, err := p.Store.GetTask(ctx, taskID)
	if err != nil {
		return Outcome{}, err
	}
	out, err := p.run(ctx, t)
	stopped := false
	if err != nil && (ctx.Err() != nil || host.IsHostFailure(err)) {
		out, stopped, err = p.blockStopped(ctx, t.ID, out, err)
	}
	if err != nil && !stopped {
		reason := "mill error: " + err.Error()
		// Record the failure even if ctx is done.
		if serr := p.endStatus(context.WithoutCancel(ctx), t.ID, store.TaskFailed, "", reason); serr != nil {
			err = errors.Join(err, fmt.Errorf("record status %s for task %s: %w", store.TaskFailed, t.ID, serr))
		}
		out.Status, out.Reason = store.TaskFailed, reason
	}
	usage, uerr := p.Store.TaskUsage(context.WithoutCancel(ctx), t.ID)
	if uerr != nil {
		err = errors.Join(err, fmt.Errorf("read usage for task %s: %w", t.ID, uerr))
	}
	out.Usage = usage
	switch out.Status {
	case store.TaskVerified:
		p.logf("%s: verified at %s (%d attempt(s) this run; task total %s)", t.ID, strx.ShortN(out.HeadSHA, 10), out.Attempts, fmtUsage(out.Usage))
	default:
		p.logf("%s: %s: %s (task total %s)", t.ID, out.Status, out.Reason, fmtUsage(out.Usage))
	}
	return out, err
}

// blockStopped blocks task id in its current phase after the run failed with runErr because
// it was stopped (ctx done: "interrupted") or the host failed (the host reason), as the other
// interrupted and host-failure exits do, so the retry costs no attempt. blocked is false, with
// runErr, when the phase cannot be read: Run then fails the task instead. An error recording
// the block itself is returned with blocked true, as the other exits through block do.
func (p *Pipeline) blockStopped(ctx context.Context, id string, out Outcome, runErr error) (_ Outcome, blocked bool, _ error) {
	wctx := context.WithoutCancel(ctx)
	reason := "interrupted"
	if ctx.Err() == nil {
		reason, out.HostFailed = HostReason(runErr.Error()), true
	}
	cur, err := p.Store.GetTask(wctx, id)
	if err != nil {
		return out, false, errors.Join(runErr, fmt.Errorf("read the phase of task %s to block it as %s: %w", id, reason, err))
	}
	p.logf("%s: %s: %v", id, reason, runErr)
	out, err = p.block(wctx, id, cur.Phase, reason, out, nil)
	return out, true, err
}

func (p *Pipeline) run(ctx context.Context, t store.Task) (Outcome, error) {
	start := func() error { return p.Store.SetTaskStatus(ctx, t.ID, store.TaskRunning, store.PhasePrepare, "") }
	if fixer := fixerOrigin(ctx); fixer || t.ReturnStatus != "" {
		// A fixer records the status it runs from, for recovery when its process is killed;
		// another run clears the one a fixer run left behind.
		start = func() error { return p.Store.StartRun(ctx, t.ID, store.PhasePrepare, fixer) }
	}
	if err := start(); err != nil {
		return Outcome{}, err
	}
	br, err := p.prepare(ctx, t)
	var be *blockedError
	if errors.As(err, &be) {
		return p.block(ctx, t.ID, store.PhasePrepare, be.reason, Outcome{}, nil)
	}
	var se *stoppedError
	if errors.As(err, &se) {
		return p.block(ctx, t.ID, store.PhasePrepare, se.stop, Outcome{RateLimited: se.rateLimited, ResetsAt: se.resetsAt, LimitRunner: se.limitRunner, Unreachable: se.unreachable, budgetRef: se.budgetRef}, nil)
	}
	if host.IsHostFailure(err) {
		return p.block(ctx, t.ID, store.PhasePrepare, HostReason(err.Error()), Outcome{HostFailed: true}, nil)
	}
	if err != nil {
		return Outcome{}, fmt.Errorf("prepare worktree: %w", err)
	}
	startSHA := branchStart(br)
	p.logf("%s: worktree %s on %s (base %s @%s)", t.ID, br.Worktree, br.Name, br.Base, strx.ShortN(br.BaseSHA, 10))

	prev, err := p.Store.MaxAttemptN(ctx, t.ID)
	if err != nil {
		return Outcome{}, err
	}
	findings, err := p.lastFindings(ctx, t.ID)
	if err != nil {
		return Outcome{}, err
	}
	bf, blocked, err := LastBlockFailure(ctx, p.Store, t.ID)
	if err != nil {
		return Outcome{}, err
	}
	if blocked {
		p.logf("%s retry: the %s gate at %s blocked it; giving the attempt its failure", t.ID, bf.Phase, strx.Short(bf.Head))
		findings = bf.Findings
	}
	// A task blocked by a full-suite gate outside an attempt gates the whole suite in every
	// attempt of this run: a pass of only what it changed would not show the block is fixed.
	fullGatePhase := ""
	if blocked {
		fullGatePhase = bf.Phase
	}
	requests, err := ScopeRequests(ctx, p.Store, t.ID)
	if err != nil {
		return Outcome{}, err
	}
	gateCmds := append([]string{p.Cfg.CheckCmd}, t.Checks...)
	limits := p.Cfg.AttemptBudget(t.Size)
	out := Outcome{}
	// A run that follows a dependency's new head (Follow) checks the moved head afresh, or
	// starts with the findings of a failed move.
	follow, following := followFrom(ctx)
	var done bool
	if !following {
		// A task blocked in its merge check after its verifier passed, with nothing changed since,
		// resumes at the merge check.
		out, done, err = p.resumeMergeCheck(ctx, t, br, startSHA, prev, out)
		if err != nil || done {
			return out, err
		}
	}

	// A task blocked after its gate passed, with nothing changed since, resumes at the verifier.
	var verFindings []prompt.Finding
	var resumed bool
	if !following {
		var at int
		if at, err = p.resumeAttempt(ctx, t.ID, prev); err != nil {
			return out, err
		}
		out, verFindings, resumed, done, err = p.resume(ctx, t, br, startSHA, at, limits, out)
		if err != nil || done {
			return out, err
		}
	}
	if following && follow.findings != nil {
		findings = follow.findings
	}
	if resumed {
		findings = verFindings
		// The resumed verifier may have run as later attempt numbers.
		if prev, err = p.Store.MaxAttemptN(ctx, t.ID); err != nil {
			return out, err
		}
	}

	// A task stacked on a sibling starts with a gate-only attempt at its current head, which
	// does not use up one of the run's implement attempts.
	stacked, err := p.stackPending(ctx, t.ID)
	if err != nil {
		return out, err
	}
	// A task blocked because its gate environment could not run a command starts with a
	// gate-only attempt at its current head too: the change may have been fine all along.
	envRetry := false
	if !stacked {
		if envRetry, err = p.envBlockPending(ctx, t.ID); err != nil {
			return out, err
		}
	}
	// So does a task blocked by a flaky gate: only the gate, not the change, was at fault.
	flakyRetry := false
	if !stacked && !envRetry {
		if flakyRetry, err = FlakyBlockPending(ctx, p.Store, t.ID); err != nil {
			return out, err
		}
	}
	// So does a task that followed its dependency's new head: its verified change was only moved.
	followRetry := following && follow.findings == nil && !stacked && !envRetry && !flakyRetry
	gateFirst := stacked || envRetry || flakyRetry || followRetry
	extra := 0
	if gateFirst {
		extra = 1
	}

	slot := AgentSlotFrom(ctx)
	// transient is set when the latest attempt ended on a transient implementer error.
	// reran counts the attempt numbers verifier re-runs and resolver runs took, and those of
	// implementers cut off by sleep or retried after a timeout: they do not use up max_attempts.
	var transient bool
	// uncounted counts the attempts that failed with only new verifier findings: they do not use up max_attempts.
	reran, uncounted := 0, 0
	// timeoutRetried is set once this run retried an implementer that timed out. retryTimeout is
	// the timeout of that retry, zero for every other attempt.
	var timeoutRetried bool
	var retryTimeout time.Duration
	// taken counts the numbers after n that the resolver runs of attempt n took.
	taken := 0
	for n := prev + 1; n <= prev+p.Cfg.MaxAttempts+extra+reran+uncounted; n, reran, taken = n+1+taken, reran+taken, 0 {
		gateOnly := gateFirst && n == prev+1
		if !gateOnly {
			out.Attempts++
		}
		logDir := filepath.Join(p.Paths.Runs, t.ID, fmt.Sprintf("a%d", n))
		transient = false
		out.slept = false

		// An attempt after a failed gate waits for an agent slot.
		if err := p.acquire(ctx, slot, runner.RoleImplementer); err != nil {
			if ctx.Err() != nil {
				return p.block(ctx, t.ID, store.PhaseImplement, "interrupted", out, nil)
			}
			if errors.Is(err, ErrAgentsPaused) {
				// No agent ran for this attempt: it is not counted.
				if !gateOnly {
					out.Attempts--
				}
				return p.pauseAuth(ctx, t, &br, n, runner.RoleImplementer, false, out)
			}
			return out, fmt.Errorf("wait for an agent slot for attempt %d: %w", n, err)
		}

		var implModel string
		if gateOnly {
			switch {
			case envRetry:
				p.logf("%s a%d gate      checking the head %s without the implementer after the gate environment was fixed", t.ID, n, strx.ShortN(br.HeadSHA, 10))
			case flakyRetry:
				p.logf("%s a%d gate      checking the head %s without the implementer after a flaky gate", t.ID, n, strx.ShortN(br.HeadSHA, 10))
			case followRetry:
				p.logf("%s a%d follow    checking the head %s without the implementer after moving onto the new head of its dependency", t.ID, n, strx.ShortN(br.HeadSHA, 10))
			default:
				p.logf("%s a%d stack     checking the head %s without the implementer after stacking", t.ID, n, strx.ShortN(br.HeadSHA, 10))
			}
			var why string
			if implModel, why, err = p.implementerModel(ctx, t, n); err != nil {
				return out, err
			}
			if implModel == "" {
				return p.block(ctx, t.ID, store.PhaseGate, why, out, nil)
			}
		} else {
			// implement
			var implWhy string
			implModel, implWhy, err = p.implementerModel(ctx, t, n)
			if err != nil {
				return out, err
			}
			if implModel == "" {
				return p.block(ctx, t.ID, store.PhaseImplement, implWhy, out, nil)
			}
			timeout := p.Cfg.Runner.AttemptTimeout.Duration
			if retryTimeout > 0 {
				timeout, retryTimeout = retryTimeout, 0
			}
			st, ar, err := p.runAttempt(ctx, t, n, runner.RoleImplementer, limits, false, func(ctx context.Context) (agentWork, error) {
				// A request recorded while the run was going or the attempt waited joins its scope.
				var err error
				if requests, err = ScopeRequests(ctx, p.Store, t.ID); err != nil {
					return agentWork{}, err
				}
				savedPatch, err := p.offeredPatch(ctx, t.ID, n)
				if err != nil {
					return agentWork{}, err
				}
				var earlier []prompt.AttemptFindings
				if n > 1 {
					if earlier, err = EarlierFindings(ctx, p.Store, t.ID); err != nil {
						return agentWork{}, err
					}
				}
				implPrompt, err := p.implementerPrompt(ctx, t, prompt.ImplementerInput{
					EarlierFindings: earlier,
					Task:            t.Spec, CheckCmd: p.Cfg.CheckCmd, RunsCheck: p.Cfg.ImplementerRunsCheck, Attempt: n - prev - extra - reran - uncounted, MaxAttempts: p.Cfg.MaxAttempts, Findings: findings, Requests: requests,
					NarrowCheck: p.Cfg.NarrowCheck, VerifyHint: p.Cfg.VerifyHint, SavedPatch: savedPatch,
				})
				if err != nil {
					return agentWork{}, err
				}
				return agentWork{model: implModel, why: implWhy, prompt: implPrompt, schema: prompt.ImplementerSchema, tools: ImplementerTools,
					timeout: timeout, dir: br.Worktree, logDir: logDir}, nil
			})
			if err != nil {
				return out, err
			}
			if st.id == 0 {
				if st.waited || st.paused {
					// The wait for budget is no attempt, nor is one whose runner is paused.
					out.Attempts--
				}
				if st.paused {
					return p.pauseAuth(ctx, t, &br, n, runner.RoleImplementer, false, out)
				}
				out.budgetRef = st.budget
				return p.block(ctx, t.ID, store.PhaseImplement, st.stop, out, nil)
			}
			if ar.authExpired {
				return p.pauseAuth(ctx, t, &br, n, runner.RoleImplementer, true, out)
			}
			out.slept = ar.slept
			if ar.stop != "" {
				out.RateLimited, out.ResetsAt, out.Unreachable, out.HostFailed = ar.rateLimited, ar.res.ResetsAt, ar.unreachable, ar.hostFailed
				if ar.unreachable || ar.hostFailed {
					// An unreachable API or a failing host is no attempt.
					out.Attempts--
				}
				if ar.rateLimited {
					out.LimitRunner = p.runnerName(runner.RoleImplementer)
				}
				// A stopped attempt leaves nothing behind: its changes go to a patch.
				saved, err := wtsave.Save(ctx, p.Store, p.Paths.Runs, t.ID, br.Worktree, br.HeadSHA, ar.stop)
				if err != nil {
					return out, fmt.Errorf("attempt %d of %s stopped (%s), and saving worktree %s failed: %w", n, t.ID, ar.stop, br.Worktree, err)
				}
				if saved.Saved {
					p.logf("%s a%d saved uncommitted changes to %s (%d file(s)); worktree reset to %s", t.ID, n, saved.Patch, len(saved.Files), strx.ShortN(br.HeadSHA, 10))
				}
				if ar.timedOut && !timeoutRetried {
					// The first timeout of this run is no attempt: the next one keeps the findings
					// this one started with and gets twice the time.
					timeoutRetried, retryTimeout = true, 2*timeout
					data := store.AttemptTimeoutRetryData{Attempt: n, Timeout: timeout.String(), RetryTimeout: retryTimeout.String()}
					if _, err := p.Store.AppendEvent(ctx, "attempt-timeout-retry", "", t.ID, data); err != nil {
						return out, fmt.Errorf("record that attempt %d of %s timed out and is retried: %w; check the database and run the task again", n, t.ID, err)
					}
					p.logf("%s a%d implementer timed out after %s; retrying once with %s", t.ID, n, timeout, retryTimeout)
					out.Attempts--
					reran++
					continue
				}
				if ar.timedOut {
					ar.stop += "; it was already retried once with twice the timeout"
				}
				return p.block(ctx, t.ID, store.PhaseImplement, ar.stop, out, nil)
			}

			var summary string
			var needsDecision bool
			switch impl, perr := prompt.ParseImplementer(ar.res.Output); {
			case ar.res.Status == runner.StatusTransient:
				// Not the task's fault: no finding, and the next attempt keeps the findings
				// this one started with. Whatever changed is committed below.
				transient = true
				if ar.slept {
					// Cut off by sleep: no attempt, and the next attempt starts at once.
					out.Attempts--
					reran++
				}
			case ar.res.Status != runner.StatusOK:
				findings = []prompt.Finding{{Source: "mill", Issue: "the implementer run failed: " + ar.res.Error}}
			case perr != nil:
				findings = []prompt.Finding{{Source: "mill", Issue: perr.Error()}}
			default:
				findings, summary, needsDecision = nil, impl.Summary, impl.NeedsDecision
			}

			// commit whatever changed, even after a failed run, so the next attempt builds on it
			msg := fmt.Sprintf("mill: %s attempt %d\n\n%s\n\nMill-Task: %s\nMill-Attempt: %d\n", t.ID, n, strings.TrimSpace(summary), t.ID, n)
			head, changed, err := commitWorktree(ctx, br.Worktree, msg)
			if host.IsHostFailure(err) {
				// git failed on the machine, not on the agent's work: no attempt.
				out.Attempts--
				out.HostFailed = true
				return p.block(ctx, t.ID, store.PhaseImplement, HostReason(fmt.Sprintf("commit attempt %d: %v", n, err)), out, nil)
			}
			if err != nil {
				return out, fmt.Errorf("commit attempt %d: %w", n, err)
			}
			if changed {
				br.HeadSHA = head
				if err := p.Store.SaveBranch(ctx, br); err != nil {
					return out, err
				}
			}
			if transient {
				continue
			}
			if needsDecision && !changed {
				// Another attempt would meet the same question: only the operator can answer it.
				// A sleep during the run does not change that, so it must not clear the block.
				out.slept = false
				return p.block(ctx, t.ID, store.PhaseImplement, strx.OneLine(summary), out, nil)
			}
			if br.HeadSHA == "" || br.HeadSHA == startSHA {
				findings = append(findings, prompt.Finding{Source: "mill", Issue: "no changes were made: the worktree is identical to its starting point"})
			}
			if len(findings) > 0 {
				if err := p.recordFindings(ctx, t.ID, n, findings); err != nil {
					return out, err
				}
				continue
			}

		}

		// rebase: the gate checks the change on the current tip of its base, as CI will.
		var conflict *prompt.Finding
		br, _, conflict, err = p.rebaseBeforeGate(ctx, t, br)
		var se *stoppedError
		if errors.As(err, &se) {
			out.RateLimited, out.ResetsAt, out.LimitRunner, out.Unreachable = se.rateLimited, se.resetsAt, se.limitRunner, se.unreachable
			out.budgetRef = se.budgetRef
			return p.block(ctx, t.ID, store.PhaseImplement, se.stop, out, nil)
		}
		if host.IsHostFailure(err) {
			out.HostFailed = true
			return p.block(ctx, t.ID, store.PhaseImplement, HostReason(err.Error()), out, nil)
		}
		if err != nil {
			return out, fmt.Errorf("rebase attempt %d before its gate: %w", n, err)
		}
		startSHA = branchStart(br)
		last, err := p.Store.MaxAttemptN(ctx, t.ID)
		if err != nil {
			return out, err
		}
		switch {
		case gateOnly && last >= n:
			// A gate-only attempt has no attempt row, so the resolver took its number: it goes
			// on as the next free one.
			reran += last + 1 - n
			n = last + 1
			logDir = filepath.Join(p.Paths.Runs, t.ID, fmt.Sprintf("a%d", n))
		case last > n:
			taken = last - n
		}
		if conflict != nil {
			p.logf("%s a%d rebase    FAIL: %s", t.ID, n, strx.OneLineMax(conflict.Issue, 160))
			findings = []prompt.Finding{*conflict}
			if err := p.recordFindings(ctx, t.ID, n, findings); err != nil {
				return out, err
			}
			continue
		}

		// owns
		outside, err := p.outsideOwns(ctx, t, br.Worktree, startSHA, n)
		if err != nil {
			return out, err
		}
		if len(outside) > 0 {
			// Files a request names are part of the task's scope: noted, never refused.
			requested := requestedFiles(requests, outside)
			var refusable []string
			for _, f := range outside {
				if !slices.Contains(requested, f) {
					refusable = append(refusable, f)
				}
			}
			owners, err := p.siblingOwners(ctx, t, refusable)
			if err != nil {
				return out, err
			}
			ev := map[string]any{"attempt": n, "files": outside, "owners": owners}
			if len(requested) > 0 {
				ev["requested"] = requested
				p.logf("%s a%d owns      %d file(s) outside owns named in requests: %s", t.ID, n, len(requested), strings.Join(requested, ", "))
			}
			refuse := len(owners) > 0 || (p.Cfg.OwnsPolicy == "enforce" && len(refusable) > 0)
			var (
				sib      store.Task
				sibFiles []string
				decision string
			)
			if refuse {
				// Refused only for files one sibling owns: stack on it instead of failing, but only
				// when the two changes really conflict.
				var ok bool
				sib, sibFiles, ok, err = p.stackOwns(ctx, t, refusable, owners)
				if err != nil {
					return out, err
				}
				if ok {
					decision, err = p.stackOwnsDecision(ctx, t, br, startSHA, sib)
					if err != nil {
						return out, err
					}
					ev["stack"] = decision
				}
			}
			if _, err := p.Store.AppendEvent(ctx, "owns-outside", "", t.ID, ev); err != nil {
				return out, err
			}
			switch decision {
			case StackConflict:
				if err := p.stackRestore(ctx, t, &br, startSHA, n, sib.ID, sibFiles); err != nil {
					return out, err
				}
				reason := fmt.Sprintf("changed %s, which task %s owns", strings.Join(sibFiles, ", "), sib.ID)
				return p.stack(ctx, t, n, sib, "owns", sibFiles, reason, out)
			case StackClean, StackSiblingNotStarted:
				why := "merges cleanly with its branch"
				if decision == StackSiblingNotStarted {
					why = "which has no commits of its own yet"
				}
				p.logf("%s a%d owns      %d file(s) owned by %s, %s: not stacking", t.ID, n, len(sibFiles), sib.ID, why)
				if p.Cfg.OwnsPolicy != "enforce" {
					// Under warn every refusable file is the sibling's: an ordinary change outside
					// owns, noted and not refused.
					refuse = false
				}
			}
			if refuse {
				var ownerIDs []string
				seen := map[string]bool{}
				for _, f := range refusable {
					ids, owned := owners[f]
					if owned {
						for _, id := range ids {
							if !seen[id] {
								seen[id] = true
								ownerIDs = append(ownerIDs, id)
							}
						}
						findings = append(findings, prompt.Finding{Source: "mill", File: f, Issue: fmt.Sprintf(ownsTaskIssue+"%s; revert it with `git restore --source %s -- %s` (delete it instead if the task created it), or edit the task to widen its owns", strings.Join(ids, ", "), strx.ShortN(startSHA, 10), f)})
					} else if p.Cfg.OwnsPolicy == "enforce" {
						findings = append(findings, prompt.Finding{Source: "mill", File: f, Issue: fmt.Sprintf(ownsOutsideIssue+"; revert it with `git restore --source %s -- %s` (delete it instead if the task created it), or edit the task to widen its owns", strx.ShortN(startSHA, 10), f)})
					}
				}
				if len(owners) > 0 {
					p.logf("%s a%d owns      %d file(s) owned by %s", t.ID, n, len(owners), strings.Join(ownerIDs, ", "))
				} else {
					p.logf("%s a%d owns      %d file(s) outside owns", t.ID, n, len(refusable))
				}
				if err := p.recordFindings(ctx, t.ID, n, findings); err != nil {
					return out, err
				}
				var refused []string
				for _, f := range refusable {
					if _, owned := owners[f]; owned || p.Cfg.OwnsPolicy == "enforce" {
						refused = append(refused, f)
					}
				}
				if reason, err := p.loopFailed(ctx, t.ID, ownsSignature(n, refused)); err != nil || reason != "" {
					return p.block(ctx, t.ID, store.PhaseImplement, reason, out, err)
				}
				continue
			}
		}

		// leftover files
		leftovers, err := leftoverFiles(ctx, t, br.Worktree, startSHA, br.HeadSHA)
		if err != nil {
			return out, fmt.Errorf("check attempt %d for leftover files: %w", n, err)
		}
		if len(leftovers) > 0 {
			findings = leftovers
			var files []string
			for _, f := range findings {
				files = append(files, f.File)
			}
			p.logf("%s a%d leftover  %d file(s) with conflict markers or left by a tool: %s", t.ID, n, len(files), strings.Join(files, ", "))
			if err := p.recordFindings(ctx, t.ID, n, findings); err != nil {
				return out, err
			}
			if reason, err := p.loopFailed(ctx, t.ID, leftoverSignature(n, files)); err != nil || reason != "" {
				return p.block(ctx, t.ID, store.PhaseImplement, reason, out, err)
			}
			continue
		}

		// gate
		gopts := gate.Options{
			Host: p.Host, Fallback: host.NewExec(), Dir: br.Worktree, Cmds: gateCmds, LogDir: logDir,
			Env: p.env(nil), ExtraEnv: p.Cfg.GateEnv, SpareProcesses: p.Cfg.SpareProcessRegexps(), Timeout: p.Cfg.GateTimeout.Duration, Nice: p.Cfg.GateNice,
			Label:     fmt.Sprintf("%s a%d gate", t.ID, n),
			ReapGrace: p.ReapGrace, ReapPoll: p.ReapPoll,
			TestReports: p.Cfg.TestReports, Probe: p.loadProbe(),
			// The task's checks run first: when one fails, check_cmd is skipped.
			NarrowFirst: len(t.Checks),
		}
		// The gate runs no agent: its agent slot is free for another task meanwhile.
		slot.Release()
		gr, err := p.taskGateFull(ctx, t, n, startSHA, br.HeadSHA, gopts, fullGatePhase)
		if err != nil {
			return out, err
		}
		if ctx.Err() != nil {
			return p.block(ctx, t.ID, store.PhaseGate, "interrupted", out, nil)
		}
		g, started := gr.gate, gr.started
		if err := p.recordGateCPU(ctx, t.ID, n, g); err != nil {
			return out, err
		}
		// Build outputs the gate left are removed; any other change it left fails the attempt.
		strayFindings, err := p.cleanAfterGate(ctx, t.ID, n, br.Worktree, br.HeadSHA)
		if err != nil {
			return out, err
		}
		if err := p.recordGatePass(ctx, t.ID, gr.pass, strayFindings); err != nil {
			return out, err
		}
		var flaky []string
		if !g.Passed && len(g.Commands) == 0 {
			// No checks configured: nothing to triage.
			p.logf("%s a%d gate      FAIL %s (%s)", t.ID, n, g.Reason, p.since(started))
			findings = append(gateFindings(g), strayFindings...)
			if err := p.recordFindings(ctx, t.ID, n, findings); err != nil {
				return out, err
			}
			continue
		}
		if !g.Passed {
			tr := gr.triage
			if tr.envMissing != nil {
				// The environment's failure, not the task's: no findings, no retry.
				p.logf("%s a%d gate      FAIL: `%s` is not on the gate's PATH (%s)", t.ID, n, tr.envMissing.Program, p.since(started))
				return p.block(ctx, t.ID, store.PhaseGate, tr.blocked, out, nil)
			}
			if tr.blocked != "" {
				// Not a failed attempt: no retry, but the findings explain the block.
				if err := p.recordFindings(ctx, t.ID, n, tr.findings); err != nil {
					return out, err
				}
				p.logf("%s a%d gate      FAIL on the starting point too (%s)", t.ID, n, p.since(started))
				out.clearTask = tr.clearTask
				return p.block(ctx, t.ID, store.PhaseGate, tr.blocked, out, nil)
			}
			if !tr.gate.Passed {
				p.logf("%s a%d gate      FAIL %s (%s)", t.ID, n, tr.gate.Reason, p.since(started))
				// Every failing test is in a file one sibling owns: stack on it instead of failing.
				sib, tests, files, ok, err := p.stackGate(ctx, t, br.Worktree, tr)
				if err != nil {
					return out, err
				}
				if ok {
					reason := fmt.Sprintf("the failing test(s) %s are in %s, which task %s owns", strings.Join(tests, ", "), strings.Join(files, ", "), sib.ID)
					return p.stack(ctx, t, n, sib, "gate", tests, reason, out)
				}
				findings = append(tr.findings, strayFindings...)
				if err := p.recordFindings(ctx, t.ID, n, findings); err != nil {
					return out, err
				}
				if reason, err := p.loopFailed(ctx, t.ID, gateSignature(ctx, br.Worktree, n, tr)); err != nil || reason != "" {
					return p.block(ctx, t.ID, store.PhaseGate, reason, out, err)
				}
				continue
			}
			g, flaky = tr.gate, tr.flaky
		}
		if len(strayFindings) > 0 {
			findings = strayFindings
			if err := p.recordFindings(ctx, t.ID, n, findings); err != nil {
				return out, err
			}
			continue
		}
		if len(flaky) > 0 {
			d, err := p.decideFlaky(ctx, t, flakyGate{n: n, dir: br.Worktree, startSHA: startSHA, head: br.HeadSHA, gate: gr})
			if ctx.Err() != nil {
				return p.block(ctx, t.ID, store.PhaseGate, "interrupted", out, nil)
			}
			if err != nil {
				return out, err
			}
			if len(d.landed) > 0 {
				return p.moveOntoFix(ctx, t.ID, d, out)
			}
			if d.reason != "" {
				out.clearGoal = d.fixGoal
				return p.block(ctx, t.ID, store.PhaseGate, d.reason, out, nil)
			}
			if len(d.findings) > 0 {
				p.logf("%s a%d gate      FAIL: flaky %s (%s)", t.ID, n, strings.Join(d.sig.Tests, ", "), p.since(started))
				findings = d.findings
				if err := p.recordFindings(ctx, t.ID, n, findings); err != nil {
					return out, err
				}
				if reason, err := p.loopFailed(ctx, t.ID, d.sig); err != nil || reason != "" {
					return p.block(ctx, t.ID, store.PhaseGate, reason, out, err)
				}
				continue
			}
		}
		p.logf("%s a%d gate      ok (%d command(s), %s)", t.ID, n, len(g.Commands), p.since(started))
		// A keeper fixer's flaky gate lets the fixer go on, but is no pass at the head: the
		// publish that follows runs its own gate there.
		if origin, _ := attemptOrigin(ctx); len(flaky) == 0 || origin == store.OriginRun {
			br.GateSHA = br.HeadSHA
			if err := p.Store.SetBranchGate(ctx, br.TaskID, br.GateSHA); err != nil {
				return out, fmt.Errorf("record the gate result for attempt %d: %w", n, err)
			}
		}

		// verify: a tree the verifier already failed is not reviewed again.
		same, err := p.sameTreeAsFailedVerdict(ctx, t.ID, br.Worktree, br.HeadSHA)
		if err != nil {
			return out, fmt.Errorf("compare attempt %d with the last failed verdict: %w", n, err)
		}
		if same {
			p.logf("%s a%d verify    skipped: the tree is the one the verifier last failed", t.ID, n)
			findings = []prompt.Finding{{Source: "mill", Issue: fmt.Sprintf("attempt %d changed nothing since the last failed verdict", n)}}
			if err := p.recordFindings(ctx, t.ID, n, findings); err != nil {
				return out, err
			}
			continue
		}
		if err := p.acquire(ctx, slot, runner.RoleVerifier); err != nil {
			if ctx.Err() != nil {
				return p.block(ctx, t.ID, store.PhaseVerify, "interrupted", out, nil)
			}
			if errors.Is(err, ErrAgentsPaused) {
				return p.pauseAuth(ctx, t, &br, n, runner.RoleVerifier, false, out)
			}
			return out, fmt.Errorf("wait for an agent slot for the verifier of attempt %d: %w", n, err)
		}
		var done bool
		v := verifyStep{
			n: n, br: br, startSHA: startSHA, logDir: logDir, gate: g, outside: outside, flaky: flaky,
			implModel: implModel, limits: limits,
		}
		if taken > 0 {
			// The verifier runs after the resolver: its number follows the resolver's.
			v.n = n + taken + 1
			v.logDir = filepath.Join(p.Paths.Runs, t.ID, fmt.Sprintf("a%d", v.n))
		}
		out, findings, done, err = p.verify(ctx, t, &v, out)
		if err != nil || done {
			return out, err
		}
		reran += v.n - n
		n, taken = v.n, 0
		if reason, err := p.uncountedReason(ctx, t.ID, n, findings, uncounted < p.Cfg.MaxAttempts); err != nil {
			return out, err
		} else if reason != "" {
			if _, err := p.Store.AppendEvent(ctx, "attempt-uncounted", "", t.ID, map[string]any{"attempt": n, "reason": reason}); err != nil {
				return out, fmt.Errorf("record that attempt %d of %s is not counted: %w", n, t.ID, err)
			}
			uncounted++
			p.logf("%s a%d verdict   not counted toward max_attempts: %s", t.ID, n, reason)
		}
	}
	if transient {
		return p.block(ctx, t.ID, "", fmt.Sprintf("transient agent errors (API timeouts or overload) exhausted the %d attempt(s); run again later with `mill run --retry-blocked`", p.Cfg.MaxAttempts), out, nil)
	}
	return p.block(ctx, t.ID, "", fmt.Sprintf("not verified after %d attempt(s); see `mill task show %s` for the last findings", p.Cfg.MaxAttempts, t.ID), out, nil)
}

// resumeAttempt returns the attempt number a run resumes at, where n is the highest one of the
// task: n itself, or the next one when a resolver run took n.
func (p *Pipeline) resumeAttempt(ctx context.Context, taskID string, n int) (int, error) {
	attempts, err := p.Store.Attempts(ctx, taskID)
	if err != nil {
		return 0, fmt.Errorf("read the attempts of %s to decide where to resume: %w", taskID, err)
	}
	resolved := false
	for _, a := range attempts {
		if a.N != n {
			continue
		}
		if a.Role != string(runner.RoleResolver) {
			return n, nil
		}
		resolved = true
	}
	if resolved {
		return n + 1, nil
	}
	return n, nil
}

// offeredPatch returns the patch saved for implementer attempt n, read and cut to
// prompt.SavedPatchLimit, or nil when there is none or its file is gone.
func (p *Pipeline) offeredPatch(ctx context.Context, id string, n int) (*prompt.SavedPatch, error) {
	path, files, ok, err := wtsave.Offered(ctx, p.Store, id, n)
	if err != nil || !ok {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the saved patch %s of %s: %w; check that it is readable", path, id, err)
	}
	sp := &prompt.SavedPatch{Files: files}
	// The patch lives in <runs>/<id>/a<m>/.
	if m, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(filepath.Dir(path)), "a")); err == nil {
		sp.Attempt = m
	}
	if len(data) > prompt.SavedPatchLimit {
		data, sp.Truncated = data[:prompt.SavedPatchLimit], true
	}
	sp.Content = string(data)
	p.logf("%s a%d implement offered the saved patch of attempt %d (%d file(s))", id, n, sp.Attempt, len(files))
	return sp, nil
}

// implementerPrompt sets the task running in implement and builds the prompt of its next
// implementer from in, adding the notes of the previous attempt and the siblings' files.
func (p *Pipeline) implementerPrompt(ctx context.Context, t store.Task, in prompt.ImplementerInput) (string, error) {
	if err := p.Store.SetTaskStatus(ctx, t.ID, store.TaskRunning, store.PhaseImplement, ""); err != nil {
		return "", err
	}
	var err error
	if in.PreviousNotes, err = p.previousNotes(ctx, t.ID); err != nil {
		return "", err
	}
	if in.SiblingFiles, err = p.siblingFiles(ctx, t); err != nil {
		return "", err
	}
	return prompt.Implementer(in), nil
}

// envBlockPending reports whether the latest attempt event of the task is
// EventGateEnvMissing: its gate could not run a command and nothing ran since, so its run
// starts by re-running the gate at its head.
func (p *Pipeline) envBlockPending(ctx context.Context, taskID string) (bool, error) {
	evs, err := p.Store.TaskEvents(ctx, taskID)
	if err != nil {
		return false, fmt.Errorf("read the events of %s to find whether its gate environment blocked it: %w", taskID, err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == EventGateEnvMissing {
			return true, nil
		}
		if slices.Contains(stackAttemptKinds, evs[i].Kind) {
			return false, nil
		}
	}
	return false, nil
}

// outsideOwns lists the files changed since startSHA in wt that are outside the task's owns;
// none when the owns policy is off.
func (p *Pipeline) outsideOwns(ctx context.Context, t store.Task, wt, startSHA string, n int) ([]string, error) {
	if p.Cfg.OwnsPolicy == "off" {
		return nil, nil
	}
	files, err := gitx.ChangedFiles(ctx, wt, startSHA)
	if err != nil {
		return nil, fmt.Errorf("list changed files for attempt %d: %w", n, err)
	}
	owns, err := p.effectiveOwns(ctx, t)
	if err != nil {
		return nil, err
	}
	return plan.OutsideOwns(owns, files), nil
}

// sameTreeAsFailedVerdict reports whether head's tree in dir is the tree of the head the
// last fail verdict of the task was given on. It is false when the task has no fail verdict
// or that verdict's head can no longer be read.
func (p *Pipeline) sameTreeAsFailedVerdict(ctx context.Context, taskID, dir, head string) (bool, error) {
	evs, err := p.Store.TaskEvents(ctx, taskID)
	if err != nil {
		return false, fmt.Errorf("read the events of %s: %w", taskID, err)
	}
	failed := ""
	for i := len(evs) - 1; i >= 0 && failed == ""; i-- {
		if evs[i].Kind != "task-verdict" {
			continue
		}
		var d struct {
			Head    string                `json:"head"`
			Verdict prompt.VerifierOutput `json:"verdict"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return false, fmt.Errorf("read the verdict event %d of %s: %w", evs[i].Seq, taskID, err)
		}
		if d.Verdict.Verdict == "fail" && d.Head != "" {
			failed = d.Head
		}
	}
	if failed == "" {
		return false, nil
	}
	if failed == head {
		return true, nil
	}
	tree, err := gitx.TreeOf(ctx, dir, head)
	if err != nil {
		return false, fmt.Errorf("read the tree of %s: %w", head, err)
	}
	failedTree, err := gitx.TreeOf(ctx, dir, failed)
	if err != nil {
		// The commit is gone (e.g. collected after a restack): nothing to compare, so verify.
		p.logf("%s the tree of %s, which the verifier last failed, cannot be read (%v); verifying", taskID, strx.ShortN(failed, 10), err)
		return false, nil
	}
	return tree == failedTree, nil
}

// verifyStep is what the verifier of attempt n reviews: the branch at br.HeadSHA against
// startSHA, with the gate result that passed on it.
type verifyStep struct {
	n         int
	br        store.Branch
	startSHA  string
	logDir    string
	gate      gate.Result
	outside   []string // changed files outside the task's owns
	flaky     []string // gate commands that passed only on a re-run
	implModel string   // the implementer's model, which picks the verifier's
	limits    budget.Limits
}

// verifierNoVerdictRetries is how many more times one pipeline run re-runs the verifier
// alone on the same change after a run that gave no verdict (an error, a transient error
// or an answer that does not parse) before the task is blocked in verify.
const verifierNoVerdictRetries = 2

// verify runs the verify step of an attempt: the verifier budget check, the verifier and its
// verdict. done means the run ends with out (verified or blocked) or err. Otherwise the
// verifier did not pass the change: findings are recorded and the next attempt starts with them.
// A verifier run without a verdict records no findings: the verifier alone runs again, as the
// next attempt number (v.n and v.logDir follow it), up to verifierNoVerdictRetries times, and
// then the task is blocked in verify, where the next run resumes. A verifier run that changed
// the worktree has no verdict too; the second such run blocks the task in verify.
func (p *Pipeline) verify(ctx context.Context, t store.Task, v *verifyStep, out Outcome) (_ Outcome, findings []prompt.Finding, done bool, err error) {
	changed := 0
	for retry := 0; ; retry++ {
		var noVerdict string
		out, findings, done, noVerdict, err = p.verifyRun(ctx, t, *v, out)
		if err != nil || done || noVerdict == "" {
			return out, findings, done, err
		}
		if verifierChanged(noVerdict) {
			changed++
		}
		if changed == 2 {
			reason := fmt.Sprintf("the verifier changed the worktree in 2 runs, the last: %s; make the checks it runs leave the worktree clean (or add their outputs to build_outputs in .mill/config.toml), then run again with `mill run --retry-blocked`", noVerdict)
			out, err = p.block(ctx, t.ID, store.PhaseVerify, reason, out, nil)
			return out, nil, true, err
		}
		if retry == verifierNoVerdictRetries {
			reason := fmt.Sprintf("the verifier gave no verdict in %d run(s), the last: %s; run again with `mill run --retry-blocked`", retry+1, noVerdict)
			out, err = p.block(ctx, t.ID, store.PhaseVerify, reason, out, nil)
			return out, nil, true, err
		}
		p.logf("%s a%d verifier  no verdict (%s); running the verifier again", t.ID, v.n, noVerdict)
		v.n++
		v.logDir = filepath.Join(p.Paths.Runs, t.ID, fmt.Sprintf("a%d", v.n))
	}
}

// verifyRun runs the verifier once. noVerdict is set, and nothing is recorded against the
// task, when the verifier ended on an error or a transient error, its answer did not parse or
// it moved HEAD or left uncommitted changes (the worktree is then reset to the head it was to
// verify): it says what went wrong.
func (p *Pipeline) verifyRun(ctx context.Context, t store.Task, v verifyStep, out Outcome) (_ Outcome, findings []prompt.Finding, done bool, noVerdict string, err error) {
	n := v.n
	var head string // the worktree's HEAD as the verifier started
	var requests []prompt.Finding
	st, vr, err := p.runAttempt(ctx, t, n, runner.RoleVerifier, v.limits, false, func(ctx context.Context) (agentWork, error) {
		if err := p.Store.SetTaskStatus(ctx, t.ID, store.TaskRunning, store.PhaseVerify, ""); err != nil {
			return agentWork{}, err
		}
		diff, err := gitx.Diff(ctx, v.br.Worktree, v.startSHA)
		if err != nil {
			return agentWork{}, err
		}
		stat, err := gitx.DiffStat(ctx, v.br.Worktree, v.startSHA)
		if err != nil {
			return agentWork{}, err
		}
		if err := writeFile(filepath.Join(v.logDir, "diff.patch"), diff); err != nil {
			return agentWork{}, err
		}
		sibs, err := p.siblings(ctx, t)
		if err != nil {
			return agentWork{}, err
		}
		bc, err := p.baseChanges(ctx, t, v.br, n)
		if err != nil {
			return agentWork{}, err
		}
		if requests, err = ScopeRequests(ctx, p.Store, t.ID); err != nil {
			return agentWork{}, err
		}
		scopeFiles, err := p.Store.TaskScopeFiles(ctx, t.ID)
		if err != nil {
			return agentWork{}, fmt.Errorf("read the scope files of %s for the verifier prompt: %w", t.ID, err)
		}
		verPrompt := prompt.Verifier(prompt.VerifierInput{ScopeFiles: scopeFiles, Task: t.Spec, BaseSHA: v.startSHA, Diff: diff, DiffStat: stat, Gate: v.gate, OutsideOwns: v.outside, Flaky: v.flaky, Siblings: sibs, BaseChanged: bc.Files, BaseChangedStat: bc.Stat, Requests: requests})
		verModel, verWhy := p.verifierModel(v.implModel)
		if head, err = gitx.RevParse(ctx, v.br.Worktree, "HEAD"); err != nil {
			return agentWork{}, fmt.Errorf("read HEAD of worktree %s before the verifier of attempt %d: %w; check that it is a git worktree", v.br.Worktree, n, err)
		}
		return agentWork{model: verModel, why: verWhy, prompt: verPrompt, schema: prompt.VerifierSchema, tools: VerifierTools,
			timeout: p.Cfg.Runner.AttemptTimeout.Duration, dir: v.br.Worktree, logDir: v.logDir}, nil
	})
	if err != nil {
		return out, nil, true, "", err
	}
	if st.id == 0 {
		if st.paused {
			br := v.br
			out, err = p.pauseAuth(ctx, t, &br, n, runner.RoleVerifier, false, out)
		} else {
			out.budgetRef = st.budget
			out, err = p.block(ctx, t.ID, store.PhaseVerify, st.stop, out, nil)
		}
		return out, nil, true, "", err
	}
	// A verifier that changed the worktree reviewed something else than the change: its
	// verdict is dropped and the worktree goes back to the head it was to verify.
	changed, err := p.checkAfterVerifier(ctx, t.ID, n, v.br.Worktree, head)
	if err != nil {
		return out, nil, true, "", err
	}
	if changed != "" {
		p.logf("%s a%d verifier  FAIL: %s", t.ID, n, changed)
	}
	if vr.authExpired {
		br := v.br
		out, err = p.pauseAuth(ctx, t, &br, n, runner.RoleVerifier, true, out)
		return out, nil, true, "", err
	}
	out.slept = out.slept || vr.slept
	if vr.stop != "" {
		out.RateLimited, out.ResetsAt, out.Unreachable, out.HostFailed = vr.rateLimited, vr.res.ResetsAt, vr.unreachable, vr.hostFailed
		if vr.rateLimited {
			out.LimitRunner = p.runnerName(runner.RoleVerifier)
		}
		out, err = p.block(ctx, t.ID, store.PhaseVerify, vr.stop, out, nil)
		return out, nil, true, "", err
	}
	if changed != "" {
		return out, nil, false, changed, nil
	}
	if vr.res.Status != runner.StatusOK {
		why := vr.res.Error
		if why == "" {
			why = "the verifier run ended with status " + string(vr.res.Status)
		}
		return out, nil, false, why, nil
	}
	verdict, perr := prompt.ParseVerifier(vr.res.Output)
	if perr != nil {
		return out, nil, false, "unusable answer: " + perr.Error(), nil
	}
	if _, err := p.Store.AppendEvent(ctx, "task-verdict", "", t.ID, map[string]any{"attempt": n, "head": v.br.HeadSHA, "verdict": verdict}); err != nil {
		return out, nil, true, "", err
	}
	blocking, followUps, err := p.recordNonBlocking(ctx, t.ID, n, verdict.Findings)
	if err != nil {
		return out, nil, true, "", err
	}
	if verdict.Verdict == "pass" {
		note := ""
		if followUps > 0 {
			note = fmt.Sprintf(" with %d follow-up(s)", followUps)
		}
		p.logf("%s a%d verdict   pass%s: %s", t.ID, n, note, strx.OneLineMax(verdict.Summary, 160))
		if err := p.recordSkippedTests(ctx, t.ID, n, v.br.Worktree, v.startSHA, v.br.HeadSHA, v.gate); err != nil {
			return out, nil, true, "", err
		}
		out, err = p.verified(ctx, t, v, out)
		return out, nil, true, "", err
	}
	findings, outScope, owners, err := p.splitOutOfScope(ctx, t, blocking, v.outside, requests)
	if err != nil {
		return out, nil, true, "", err
	}
	if len(outScope) > 0 {
		if _, err := p.Store.AppendEvent(ctx, "verifier-out-of-scope", "", t.ID, map[string]any{"attempt": n, "findings": outScope, "owners": owners}); err != nil {
			return out, nil, true, "", err
		}
		p.logf("%s a%d verdict   %d finding(s) in files other tasks own, left to them", t.ID, n, len(outScope))
	}
	findings, gateReq, gateFiles, err := p.splitGateRequired(ctx, t, findings, v.outside)
	if err != nil {
		return out, nil, true, "", err
	}
	if len(gateReq) > 0 {
		if _, err := p.Store.AppendEvent(ctx, "owns-gate-required", "", t.ID, map[string]any{"attempt": n, "files": gateFiles, "findings": gateReq}); err != nil {
			return out, nil, true, "", err
		}
		p.logf("%s a%d verdict   note: %s changed outside owns; the gate needs it", t.ID, n, strings.Join(gateFiles, ", "))
	}
	if len(outScope)+len(gateReq) > 0 && len(findings) == 0 {
		if len(outScope) > 0 {
			p.logf("%s a%d verdict   pass with notes: %d out-of-scope finding(s)", t.ID, n, len(outScope))
		} else {
			p.logf("%s a%d verdict   pass with notes: %d gate-required finding(s)", t.ID, n, len(gateReq))
		}
		if err := p.recordSkippedTests(ctx, t.ID, n, v.br.Worktree, v.startSHA, v.br.HeadSHA, v.gate); err != nil {
			return out, nil, true, "", err
		}
		out, err = p.verified(ctx, t, v, out)
		return out, nil, true, "", err
	}
	note := ""
	if followUps > 0 {
		note = fmt.Sprintf(", %d follow-up(s)", followUps)
	}
	p.logf("%s a%d verdict   fail: %d finding(s)%s", t.ID, n, len(findings), note)
	if err := p.recordFindings(ctx, t.ID, n, findings); err != nil {
		return out, nil, true, "", err
	}
	return out, findings, false, "", nil
}

// recordNonBlocking records the non-blocking findings of a verdict on attempt n as follow-ups
// of the task. It returns the blocking findings and the number of follow-ups.
func (p *Pipeline) recordNonBlocking(ctx context.Context, taskID string, n int, findings []prompt.Finding) (blocking []prompt.Finding, followUps int, err error) {
	var rest []prompt.Finding
	for _, f := range findings {
		if f.NonBlocking {
			rest = append(rest, f)
		} else {
			blocking = append(blocking, f)
		}
	}
	if len(rest) > 0 {
		if err := p.Store.RecordFollowUps(ctx, taskID, n, rest); err != nil {
			return nil, 0, fmt.Errorf("keep the non-blocking findings of attempt %d: %w; check the mill database and run again", n, err)
		}
	}
	return blocking, len(rest), nil
}

// verified runs the merge check on the task, running in the merge-check phase, and marks it
// verified at v.br.HeadSHA only when that passes. A failed check sends it back to pending (the
// outcome is then OutcomeReopened); an interrupted one blocks it in the merge-check phase, from
// where the next run resumes at the merge check. The task is never verified in between.
func (p *Pipeline) verified(ctx context.Context, t store.Task, v verifyStep, out Outcome) (Outcome, error) {
	if err := p.Store.SetTaskStatus(ctx, t.ID, store.TaskRunning, store.PhaseMergeCheck, ""); err != nil {
		return out, err
	}
	reopened, reason, err := p.mergeCheck(ctx, t, v.br, v.startSHA, v.n)
	if errors.Is(err, errMergeCheckInterrupted) {
		p.logf("%s a%d %v", t.ID, v.n, err)
		return p.block(ctx, t.ID, store.PhaseMergeCheck, "interrupted", out, nil)
	}
	if err != nil {
		return out, err
	}
	if reopened {
		out.Status, out.Reason = OutcomeReopened, reason
		return out, nil
	}
	if err := p.endStatus(ctx, t.ID, store.TaskVerified, "", ""); err != nil {
		return out, err
	}
	out.Status, out.HeadSHA = store.TaskVerified, v.br.HeadSHA
	p.restackDependents(ctx, t, v.br)
	return out, nil
}

// SkippedTestsEvent is the kind of the event listing the test skips a task added.
// OldSkippedTestsEvent is the kind earlier versions wrote; readers accept both.
const (
	SkippedTestsEvent    = "skipped-tests"
	OldSkippedTestsEvent = "skipped_tests"
)

// baseChanges finds what changed on t's base since it started that concerns it, for the
// verifier of attempt n, and records a base-changed event when there is anything. When the
// changes cannot be found, it logs that and returns none: the verifier runs without them.
func (p *Pipeline) baseChanges(ctx context.Context, t store.Task, br store.Branch, n int) (BaseChanges, error) {
	bc, err := FindBaseChanges(ctx, p.Paths.Root, p.Cfg, t, br)
	if err != nil {
		p.logf("%s a%d base changes: %v; verifying without them", t.ID, n, err)
		return BaseChanges{}, nil
	}
	if len(bc.Files) == 0 {
		return bc, nil
	}
	if _, err := p.Store.AppendEvent(ctx, "base-changed", "", t.ID, map[string]any{"attempt": n, "base": bc.Base, "from": bc.From, "to": bc.To, "files": bc.Files}); err != nil {
		return BaseChanges{}, fmt.Errorf("record the base changes of task %s; check the mill database and run the verification again: %w", t.ID, err)
	}
	return bc, nil
}

// recordSkippedTests appends a skipped-tests event listing the test skips the task added
// between startSHA and head, when there are any, naming the skipped tests that the test
// reports of g, the gate that passed on head, list. When there are none but an earlier attempt
// recorded skips, it appends an empty event so readers stop showing the stale ones. A
// detection failure is returned: the task is not verified without the check.
func (p *Pipeline) recordSkippedTests(ctx context.Context, taskID string, n int, dir, startSHA, head string, g gate.Result) error {
	skips, err := skiptest.Added(ctx, dir, startSHA, head, p.Cfg.SkipPatterns)
	if err != nil {
		return fmt.Errorf("%s: detect skipped tests: %w", taskID, err)
	}
	if len(skips) == 0 {
		stale, err := p.hasRecordedSkips(ctx, taskID)
		if err != nil || !stale {
			return err
		}
		p.logf("%s a%d added no test skips: clearing the skips an earlier attempt recorded", taskID, n)
		_, err = p.Store.AppendEvent(ctx, SkippedTestsEvent, "", taskID, map[string]any{"attempt": n, "head": head, "skips": []skiptest.Skip{}})
		return err
	}
	var skipped []skiptest.Skipped
	for _, c := range g.Commands {
		if c.Tests == nil {
			continue
		}
		for _, tc := range c.Tests.Skipped {
			skipped = append(skipped, skiptest.Skipped{Package: tc.Package, Name: tc.Name, Output: tc.Output})
		}
	}
	skips = skiptest.Name(skips, skipped)
	p.logf("%s a%d added %d test skip(s)", taskID, n, len(skips))
	_, err = p.Store.AppendEvent(ctx, SkippedTestsEvent, "", taskID, map[string]any{"attempt": n, "head": head, "skips": skips})
	return err
}

// hasRecordedSkips reports whether the task's latest skipped-tests event (either kind) lists
// any skips.
func (p *Pipeline) hasRecordedSkips(ctx context.Context, taskID string) (bool, error) {
	evs, err := p.Store.TaskEvents(ctx, taskID)
	if err != nil {
		return false, fmt.Errorf("%s: read skipped-tests events: %w", taskID, err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != SkippedTestsEvent && evs[i].Kind != OldSkippedTestsEvent {
			continue
		}
		var d struct {
			Skips []skiptest.Skip `json:"skips"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return false, fmt.Errorf("%s: corrupt skipped-tests event %d: %w", taskID, evs[i].Seq, err)
		}
		return len(d.Skips) > 0, nil
	}
	return false, nil
}

// DefaultGateSlotPoll is how often a gate waiting for a slot checks again when
// Pipeline.GateSlotPoll is zero.
const DefaultGateSlotPoll = 100 * time.Millisecond

func (p *Pipeline) maxParallelGates() int {
	n := 1
	switch {
	case p.MaxParallelGates > 0:
		n = p.MaxParallelGates
	case p.Cfg.MaxParallelGates > 0:
		n = p.Cfg.MaxParallelGates
	}
	if p.GatePower != nil {
		if maxGates, _, _ := p.GatePower(); maxGates > 0 && maxGates < n {
			n = maxGates
		}
	}
	return n
}

// waitGatePower returns once GatePower holds no gate, asking again every gateSlotPoll, or
// with ctx's error when ctx ends first. onWait is called once, with the reason, when the
// gate starts to wait.
func (p *Pipeline) waitGatePower(ctx context.Context, onWait func(reason string) error) error {
	if p.GatePower == nil {
		return nil
	}
	waited := false
	for {
		_, hold, reason := p.GatePower()
		if !hold {
			return ctx.Err()
		}
		if !waited {
			waited = true
			if err := onWait(reason); err != nil {
				return err
			}
		}
		t := time.NewTimer(p.gateSlotPoll())
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
	}
}

func (p *Pipeline) gateSlotPoll() time.Duration {
	if p.GateSlotPoll > 0 {
		return p.GateSlotPoll
	}
	return DefaultGateSlotPoll
}

// DefaultLoadPoll is how often a gate waiting for the load to drop reads it again when
// Pipeline.LoadPoll is zero.
const DefaultLoadPoll = 15 * time.Second

func (p *Pipeline) loadProbe() sysload.Probe {
	if p.LoadProbe != nil {
		return p.LoadProbe
	}
	return sysload.System()
}

// gateLoad is the load wait of a gate (gate_max_load, gate_load_wait); onWait (if not nil)
// is called once, with the load and gate_max_load, when the gate starts to wait.
// A zero gate_load_wait never waits.
func (p *Pipeline) gateLoad(onWait func(load, maxLoad float64)) *gate.LoadWait {
	probe := p.loadProbe()
	poll := p.LoadPoll
	if poll <= 0 {
		poll = DefaultLoadPoll
	}
	lw := &gate.LoadWait{
		Probe: probe, Max: p.Cfg.MaxLoad(probe.CPUs()), Wait: p.Cfg.GateLoadWait.Duration, Poll: poll,
		Now: p.now, Logf: p.logf,
	}
	if onWait != nil {
		lw.OnWait = func(load float64) { onWait(load, lw.Max) }
	}
	if lw.Wait <= 0 {
		lw.Max = 0
	}
	return lw
}

// GateSlot is the gate slot request for h: one of the max_parallel_gates slots, polled
// every gateSlotPoll; onWait (if not nil) is called once when every slot is held.
func (p *Pipeline) GateSlot(h store.GateHolder, onWait func()) *gate.Slot {
	if h.PID == 0 {
		h.PID = os.Getpid()
	}
	return &gate.Slot{Store: p.Store, Holder: h, Max: p.maxParallelGates(), Poll: p.gateSlotPoll(), OnWait: onWait}
}

// gateQueuePriority is the queue priority of the gate of task t: 1 when the task was already
// verified or published, so its gate gets a freed slot before the gates of new work; else 0.
func (p *Pipeline) gateQueuePriority(ctx context.Context, t store.Task) (int, error) {
	if t.Status == store.TaskVerified || t.Status == store.TaskPublished {
		return 1, nil
	}
	br, err := p.Store.GetBranch(ctx, t.ID)
	if errors.Is(err, store.ErrNotFound) {
		return 0, nil // never published: it has no branch row yet
	}
	if err != nil {
		return 0, fmt.Errorf("gate priority of task %s: read its branch: %w; check the mill database", t.ID, err)
	}
	if br.PublishedSHA != "" {
		return 1, nil
	}
	return 0, nil
}

// errNoGateEnd is the error of a task gate run with no gate executor to wait on.
var errNoGateEnd = errors.New("the pipeline has no GateEnd (nor WithGateEnd in its context), the end signal of the gate executor that runs queued gate commands; start the pipeline from a scheduler or `mill task run`, which set it")

// gateEnd is the end signal the gates of a run under ctx wait on: GateEnd, else the one
// WithGateEnd put in ctx; nil when there is none.
func (p *Pipeline) gateEnd(ctx context.Context) <-chan struct{} {
	if p.GateEnd != nil {
		return p.GateEnd
	}
	end, _ := ctx.Value(gateEndKey{}).(<-chan struct{})
	return end
}

// HasGateEnd reports whether a run of the pipeline under ctx has a gate executor to wait on
// (GateEnd or WithGateEnd). A caller that runs the pipeline without one starts its own
// executor and passes its end with WithGateEnd.
func (p *Pipeline) HasGateEnd(ctx context.Context) bool {
	return p.gateEnd(ctx) != nil
}

type gateEndKey struct{}

// WithGateEnd returns ctx carrying end, the end signal of the gate executor that runs the gate
// commands queued by the pipelines run under ctx: the GateEnd of a pipeline that sets none.
func WithGateEnd(ctx context.Context, end <-chan struct{}) context.Context {
	return context.WithValue(ctx, gateEndKey{}, end)
}

func (p *Pipeline) gateAwaitPoll() time.Duration {
	if p.GateAwaitPoll > 0 {
		return p.GateAwaitPoll
	}
	return gatecmd.DefaultAwaitPoll
}

// gateRun is the outcome of a task's gate, with its triage when it failed.
type gateRun struct {
	gate    gate.Result
	triage  triageResult // set when the gate failed with commands that ran
	started time.Time    // when the slot was taken and the gate began
	// pass is the outright pass to store for reuse, set only when the gate ran and passed
	// outright; the caller records it once the worktree is found clean (see recordGatePass).
	pass *gatePass
}

// recordGateCPU adds the CPU time of the gate that checked attempt n to the CPU time of the
// implementer attempt n in the store. A gate whose CPU time is unknown (or that ran nothing,
// like a reused pass) adds nothing, and an attempt whose own CPU time is unknown stays unknown:
// a partial sum would pass for the whole.
func (p *Pipeline) recordGateCPU(ctx context.Context, taskID string, n int, g gate.Result) error {
	if !g.CPUKnown {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	attempts, err := p.Store.Attempts(ctx, taskID)
	if err != nil {
		return fmt.Errorf("record the CPU time of the gate of attempt %d of %s: %w", n, taskID, err)
	}
	for _, a := range attempts {
		if a.N != n || a.Role != string(runner.RoleImplementer) {
			continue
		}
		if a.CPU == nil {
			return nil
		}
		if err := p.Store.SetAttemptCPU(ctx, a.ID, *a.CPU+g.CPU); err != nil {
			return fmt.Errorf("record the CPU time of the gate of attempt %d of %s: %w", n, taskID, err)
		}
		return nil
	}
	return nil
}

// taskGate runs the task's gate as a queued gate command: a stored pass of the same tree is
// reused, else the task waits for the load to drop (phase PhaseLoadWait), the gate is queued
// (gatecmd.Queue) and the task waits in phase PhaseGateWait
// until a gate executor has run it; a failure is then triaged inside a gate slot. The caller
// checks ctx afterwards: an interrupted gate (or wait for it) is meaningless.
func (p *Pipeline) taskGate(ctx context.Context, t store.Task, n int, startSHA, head string, gopts gate.Options) (gr gateRun, err error) {
	return p.taskGateFull(ctx, t, n, startSHA, head, gopts, "")
}

// taskGateFull is taskGate with the phase of the block failure the run started with. When
// fullPhase names the gate (publish, rebase, keeper or sync) that blocked the task, the gate
// runs the full suite with no changed-files list and reuses only a full pass, as publish
// does; otherwise it is scoped to what the attempt changed.
func (p *Pipeline) taskGateFull(ctx context.Context, t store.Task, n int, startSHA, head string, gopts gate.Options, fullPhase string) (gr gateRun, err error) {
	// With no gate executor to wait on, nothing is reused or queued: a queued command would be
	// left for another process's executor.
	end := p.gateEnd(ctx)
	if end == nil {
		return gr, fmt.Errorf("gate of attempt %d of task %s: %w", n, t.ID, errNoGateEnd)
	}
	tree, err := gitx.HeadTree(ctx, gopts.Dir)
	if err != nil {
		return gr, fmt.Errorf("gate of attempt %d: %w", n, err)
	}
	// On battery below battery_min_level no gate starts: it waits before it is queued.
	if err := p.waitGatePower(ctx, func(reason string) error {
		p.logf("%s a%d gate      waiting: %s", t.ID, n, reason)
		return p.Store.SetTaskStatus(ctx, t.ID, store.TaskRunning, store.PhaseGateWait, "waiting: "+reason)
	}); err != nil {
		if ctx.Err() != nil {
			return gr, nil // interrupted while waiting: no command ran
		}
		return gr, fmt.Errorf("gate of attempt %d: %w", n, err)
	}
	// The task's gate may scope itself to what the attempt changed; other gates run in full,
	// and so does the gate of a task a full-suite gate blocked.
	var fingerprint string
	if fullPhase != "" {
		gopts.ChangedFiles = nil
		fingerprint = store.GateFingerprint(p.Cfg.CheckCmd, t.Checks, p.Cfg.GateEnv, p.Cfg.TestReports)
		p.logf("%s a%d gate      runs the full suite: the task was blocked by the %s gate", t.ID, n, fullPhase)
	} else {
		gopts.ChangedFiles, err = attemptChangedFiles(ctx, gopts.Dir, startSHA, head)
		if err != nil {
			if ctx.Err() != nil {
				return gr, nil // interrupted: no command ran
			}
			return gr, fmt.Errorf("gate of attempt %d of task %s: %w", n, t.ID, err)
		}
		fingerprint = p.scopedFingerprint(t, gopts.ChangedFiles)
	}
	in := gatecmd.Input{
		Commit: head, TaskID: t.ID, Dir: gopts.Dir, Cmds: gopts.Cmds, ChangedFiles: gopts.ChangedFiles,
		Fingerprint: fingerprint, Label: gopts.Label, LogDir: gopts.LogDir, Root: p.Paths.Root,
		// A failure is triaged inside the gate command, so its re-runs and its run on the
		// starting point hold the command's gate slot.
		Triage: &gatecmd.TriageInput{Base: startSHA}, NarrowFirst: gopts.NarrowFirst,
		// The pass is recorded by the caller (recordGatePass) once the worktree is clean.
		NoRecordPass: true,
		// The task waits for the load below, in phase PhaseLoadWait, before it queues the gate.
		NoLoadWait: true,
	}
	deps := gatecmd.Deps{Store: p.Store, Paths: p.Paths}
	reused, ok, err := gatecmd.ReusedSpec(ctx, deps, in, gatecmd.Hooks{
		OnReuse: func(ctx context.Context, g gate.Result, reusedFrom string) error {
			if err := p.Store.SetTaskStatus(ctx, t.ID, store.TaskRunning, store.PhaseGate, ""); err != nil {
				return err
			}
			if _, err := p.Store.AppendEvent(ctx, "task-gate", "", t.ID, map[string]any{"attempt": n, "head": head, "result": g, "reused": true, "tree": tree, "reused_from": reusedFrom}); err != nil {
				return err
			}
			p.logf("%s a%d gate reused (tree %s)", t.ID, n, tree)
			return nil
		},
	})
	if err != nil {
		if ctx.Err() != nil {
			return gr, nil // interrupted: no command ran
		}
		return gr, fmt.Errorf("gate of attempt %d of task %s: %w", n, t.ID, err)
	}
	if ok {
		gr.gate, gr.started = reused.Result, p.now()
		return gr, nil
	}
	var loadErr error
	if err := gate.WaitLoad(ctx, p.gateLoad(func(load, maxLoad float64) {
		reason := fmt.Sprintf("waiting for load (%.2f > gate_max_load %g)", load, maxLoad)
		loadErr = p.Store.SetTaskStatus(ctx, t.ID, store.TaskRunning, store.PhaseLoadWait, reason)
		p.logf("%s a%d gate      %s", t.ID, n, reason)
	})); err != nil {
		if ctx.Err() != nil && loadErr == nil {
			return gr, nil // interrupted while waiting for the load: nothing was queued
		}
		return gr, fmt.Errorf("gate of attempt %d of task %s: %w", n, t.ID, errors.Join(err, loadErr))
	}
	if loadErr != nil {
		return gr, fmt.Errorf("gate of attempt %d of task %s: %w", n, t.ID, loadErr)
	}
	prio, err := p.gateQueuePriority(ctx, t)
	if err != nil {
		return gr, fmt.Errorf("gate of attempt %d of task %s: %w", n, t.ID, err)
	}
	id, err := gatecmd.Queue(ctx, p.Store, in, prio, fmt.Sprintf("gate of attempt %d of %s", n, t.ID), p.now())
	if err != nil {
		if ctx.Err() != nil {
			return gr, nil // interrupted: nothing was queued
		}
		return gr, fmt.Errorf("gate of attempt %d of task %s: %w", n, t.ID, err)
	}
	if err := p.Store.SetTaskStatus(ctx, t.ID, store.TaskRunning, store.PhaseGateWait, ""); err != nil {
		return gr, fmt.Errorf("gate of attempt %d of task %s: %w", n, t.ID, err)
	}
	p.logf("%s a%d gate      queued as gate command %d", t.ID, n, id)
	gr.started = p.now()
	if _, err := gatecmd.Await(ctx, p.Store, id, p.gateAwaitPoll(), end); err != nil {
		if ctx.Err() != nil {
			return gr, nil // interrupted while waiting: the gate command goes on without us
		}
		return gr, fmt.Errorf("gate of attempt %d of task %s: %w", n, t.ID, err)
	}
	g, tg, state, reason, err := gatecmd.ResultTriaged(ctx, p.Store, id)
	if err != nil {
		return gr, fmt.Errorf("gate of attempt %d of task %s: %w", n, t.ID, err)
	}
	if state == store.CommandSkipped {
		return gr, fmt.Errorf("gate of attempt %d of task %s: gate command %d was skipped: %s; retry the task", n, t.ID, id, reason)
	}
	if tg != nil {
		g = tg.Ran // the event and the attempt record the first run, the triage its re-runs
	}
	// Record the leftovers and the gate even when ctx is done, so an interrupted gate blocks
	// the task as interrupted instead of failing it on the event write.
	if err := p.logGateLeftovers(context.WithoutCancel(ctx), t.ID, n, g); err != nil {
		return gr, err
	}
	if _, err := p.Store.AppendEvent(context.WithoutCancel(ctx), "task-gate", "", t.ID, map[string]any{"attempt": n, "head": head, "result": g}); err != nil {
		return gr, err
	}
	gr.gate = g
	if g.Passed {
		gr.pass = outrightPass(ctx, tree, fingerprint, g)
	}
	if tg == nil || ctx.Err() != nil {
		return gr, nil
	}
	for _, r := range tg.Leftovers {
		p.logGateRunLeftovers(ctx, t.ID, r.Step, r.Result)
	}
	var flakySeq int64
	if to := tg.Outcome; len(to.Flaky) > 0 {
		if flakySeq, err = p.recordFlaky(ctx, t, n, to.Flaky, to.FlakyTests, to.FlakyRuns); err != nil {
			return gr, err
		}
	}
	gr.triage, err = p.triage(ctx, t, n, startSHA, tg.Outcome)
	gr.triage.flakySeq = flakySeq
	return gr, err
}

// attemptChangedFiles lists the paths head changes relative to base in dir, both the old and
// the new path of a rename. The list is never nil, so the gate is told when nothing changed.
func attemptChangedFiles(ctx context.Context, dir, base, head string) ([]string, error) {
	args := []string{"diff", "--name-only", "--no-renames", "--no-color", "--no-ext-diff", "-z", base + "..." + head, "--"}
	out, err := gitx.Run(ctx, dir, args...)
	if err != nil {
		return nil, fmt.Errorf("list its changed files with `git diff --name-only %s...%s` in %s: %w; check that the worktree and both commits exist, then retry the task", base, head, dir, err)
	}
	files := []string{}
	for _, f := range strings.Split(out, "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	return files, nil
}

// scopedFingerprint is the reuse fingerprint of a gate scoped to the changed files. It differs
// from the store.GateFingerprint of a full gate, so neither reuses a pass of the other. The NUL
// separators cannot occur in a check_cmd or a path.
func (p *Pipeline) scopedFingerprint(t store.Task, changed []string) string {
	scope := append([]string{p.Cfg.CheckCmd, "scope=changed"}, slices.Sorted(slices.Values(changed))...)
	return store.GateFingerprint(strings.Join(scope, "\x00"), t.Checks, p.Cfg.GateEnv, p.Cfg.TestReports)
}

// prepare creates (or reattaches) the task's branch and worktree (TP1).
func (p *Pipeline) prepare(ctx context.Context, t store.Task) (store.Branch, error) {
	name := BranchName(t.ID)
	wt := filepath.Join(p.Cfg.Worktrees(p.Paths.Root, p.Home), t.ID)

	br, err := p.Store.GetBranch(ctx, t.ID)
	switch {
	case err == nil:
		// A retry: keep the original base so diffs stay comparable (GT3).
		if br.Worktree != "" {
			wt = br.Worktree
		}
		// A killed run may have left uncommitted work or a merge or rebase halfway: save it as
		// a patch and start from the branch's head. A rebase halfway detaches HEAD, so it is
		// aborted before the worktree is checked to be on the branch. Resetting to the branch
		// ref, not HEAD, never moves the branch to the commit a rebase stopped at.
		head := "refs/heads/" + name
		save := func() error {
			saved, err := wtsave.Save(ctx, p.Store, p.Paths.Runs, t.ID, wt, head, "prepare found uncommitted changes")
			if err != nil {
				return fmt.Errorf("prepare worktree %s: %w", wt, err)
			}
			if saved.Saved {
				p.logf("%s: saved uncommitted changes to %s (%d file(s)); worktree reset to %s", t.ID, saved.Patch, len(saved.Files), name)
			}
			return nil
		}
		savedEarly := false
		if _, statErr := os.Stat(wt); statErr == nil && !gitx.IsWorktreeOn(ctx, wt, name) {
			if rebase, rerr := gitx.RebaseInProgress(ctx, wt); rerr == nil && rebase {
				if err := save(); err != nil {
					return br, err
				}
				savedEarly = true
			}
		}
		if !gitx.IsWorktreeOn(ctx, wt, name) {
			if !gitx.BranchExists(ctx, p.Paths.Root, name) {
				return br, fmt.Errorf("branch %s is recorded but missing from git", name)
			}
			if err := gitx.PruneWorktrees(ctx, p.Paths.Root); err != nil {
				return br, err
			}
			if _, statErr := os.Stat(wt); statErr == nil {
				return br, fmt.Errorf("%s exists but is not a worktree on %s; move it away and retry", wt, name)
			}
			if err := gitx.AddWorktreeForBranch(ctx, p.Paths.Root, wt, name); err != nil {
				return br, err
			}
		}
		br.Worktree = wt
		if !savedEarly {
			if err := save(); err != nil {
				return br, err
			}
		}
		if head, err := gitx.RevParse(ctx, wt, "HEAD"); err == nil {
			br.HeadSHA = head
		}
		// Never keep an older version of a dependency: move onto its current head.
		if br, err = p.followParentHead(ctx, t, br); err != nil {
			return br, err
		}
	case errors.Is(err, store.ErrNotFound):
		if gitx.BranchExists(ctx, p.Paths.Root, name) {
			return br, fmt.Errorf("branch %s already exists in git but mill has no record of it; delete or rename it", name)
		}
		if _, statErr := os.Stat(wt); statErr == nil {
			return br, fmt.Errorf("worktree path %s already exists; move it away and retry", wt)
		}
		base, baseSHA, merges, err := p.baseFor(ctx, t)
		if err != nil {
			return br, err
		}
		if err := os.MkdirAll(filepath.Dir(wt), 0o755); err != nil {
			return br, err
		}
		if err := gitx.AddWorktree(ctx, p.Paths.Root, wt, name, baseSHA); err != nil {
			return br, err
		}
		// From here on this call owns the branch and worktree; remove them if preparing fails
		// before the branch is recorded.
		fail := func(err error) (store.Branch, error) {
			return br, errors.Join(err, p.removeCreated(ctx, wt, name))
		}
		for _, m := range merges {
			// On failure mergeDependency has already removed the worktree and branch, so a
			// retry starts clean.
			if err := p.mergeDependency(ctx, t, wt, name, m); err != nil {
				return br, err
			}
		}
		startSHA, err := gitx.RevParse(ctx, wt, "HEAD")
		if err != nil {
			return fail(err)
		}
		br = store.Branch{TaskID: t.ID, Name: name, Base: base, BaseSHA: baseSHA, StartSHA: startSHA, HeadSHA: startSHA, Worktree: wt}
		if err := p.Store.SaveBranch(ctx, br); err != nil {
			return fail(err)
		}
		return br, nil
	default:
		return br, err
	}
	return br, p.Store.SaveBranch(ctx, br)
}

// removeCreated removes a worktree and branch this call just created. The worktree holds only
// the starting point, so it is removed with force.
func (p *Pipeline) removeCreated(ctx context.Context, wt, name string) error {
	ctx = context.WithoutCancel(ctx)
	var errs []error
	if err := gitx.RemoveWorktree(ctx, p.Paths.Root, wt); err != nil {
		errs = append(errs, fmt.Errorf("removing worktree %s failed: %w", wt, err))
	}
	if err := gitx.DeleteBranch(ctx, p.Paths.Root, name); err != nil {
		errs = append(errs, fmt.Errorf("deleting branch %s failed: %w", name, err))
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("cleanup after failed preparation left branch %s and worktree %s behind; remove them by hand (git worktree remove --force, git branch -D): %w", name, wt, errors.Join(errs...))
}

type mergeDep struct{ id, branch, rev, message string }

// baseFor decides what a new task branch starts from (see the goal base rules, worked out by
// fanin.Start) and what must be merged into it afterwards. A landed dependency's code is in
// the base branch, so its own branch is never used.
func (p *Pipeline) baseFor(ctx context.Context, t store.Task) (base, baseSHA string, merges []mergeDep, err error) {
	tg, err := fanin.Start(ctx, p.Store, p.Cfg, p.Paths.Root, t)
	if err != nil {
		return "", "", nil, err
	}
	if tg.Wait != "" {
		return "", "", nil, &blockedError{tg.Wait}
	}
	if tg.Warning != "" {
		p.logf("%s: warning: %s", t.ID, tg.Warning)
	}
	name := BranchName(t.ID)
	for _, m := range tg.Merges() {
		msg := fmt.Sprintf("mill: merge %s (dependency %s) into %s", m.Branch, m.ID, name)
		if tg.Upstream != nil && m.Branch == tg.Upstream.Branch {
			msg = fmt.Sprintf("mill: merge %s (landed dependencies) into %s", m.Branch, name)
		}
		merges = append(merges, mergeDep{id: m.ID, branch: m.Branch, rev: m.Head, message: msg})
	}
	return tg.Base, tg.BaseSHA, merges, nil
}

// agentRun is the outcome of one agent run.
type agentRun struct {
	res  runner.Result
	stop string // non-empty: the task must stop (budget exceeded, rate limited, interrupted, timed out)
	// rateLimited is true when the run hit the account's usage limit.
	rateLimited bool
	// unreachable is true when the run could not reach the API.
	unreachable bool
	// hostFailed is true when the run ended because the host or the machine failed.
	hostFailed bool
	// authExpired is true when the runner's login expired or its credentials were rejected.
	authExpired bool
	// slept is true when the machine slept during the run. A timeout or failure of a run
	// that slept is turned into a transient result.
	slept bool
	// timedOut is true when the run hit its timeout. It is false when the machine slept during
	// the run or the task's own context was cancelled.
	timedOut bool
}

// agent runs one agent as attempt row id, which runAttempt inserted, with budget
// enforcement (BG1) and records how the attempt ended.
// model is the model the agent runs on and modelWhy why it was chosen; both are recorded on
// the attempt. The run is stopped after timeout.
func (p *Pipeline) agent(ctx context.Context, t store.Task, id int64, n int, role runner.Role, model, modelWhy, promptText string,
	schema json.RawMessage, tools []string, limits budget.Limits, timeout time.Duration, dir, logDir string) (agentRun, error) {
	if err := p.Store.SetAttemptRunner(ctx, id, p.runnerName(role)); err != nil {
		return agentRun{}, errors.Join(err, p.cancelStart(ctx, id))
	}
	if err := p.Store.SetAttemptModel(ctx, id, model, modelWhy); err != nil {
		return agentRun{}, errors.Join(err, p.cancelStart(ctx, id))
	}
	marker := host.NewMarker(t.ID, fmt.Sprintf("a%d", n), string(role))
	if err := p.Store.SetAttemptMarker(ctx, id, marker); err != nil {
		return agentRun{}, errors.Join(err, p.cancelStart(ctx, id))
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var mu sync.Mutex
	var spent budget.Usage
	var over string
	var startErr error
	started := p.now()
	live := p.startLiveUsage(ctx, id, t.ID, model)
	defer live.stop() // also on a runner panic; the normal path stops it explicitly below
	var watch *host.GroupWatch
	rootPID := 0 // the worker's pid, which the group watch was started on
	stopWatch := func() ([]int, time.Time, int) {
		mu.Lock()
		w, pid := watch, rootPID
		mu.Unlock()
		if w == nil {
			return nil, time.Time{}, 0
		}
		return w.Stop(), w.Since(), pid
	}
	defer stopWatch() // also on a runner panic; the normal path stops it explicitly below
	var recordWarn, sampleWarn sync.Once
	var span *sleepwatch.Span
	if p.Sleep != nil {
		span = p.Sleep.Start()
	}
	res, runErr := p.Runner.Run(rctx, runner.Request{
		Role: role, TaskID: t.ID, Prompt: promptText, Dir: dir, Schema: schema, Tools: tools,
		Model: model, Budget: limits, Count: p.Cfg.Budget.Count,
		Name:   fmt.Sprintf("%s a%d %s", t.ID, n, role),
		LogDir: logDir, ProtectedPaths: []string{p.Paths.MillDir}, Env: host.WithMarker(p.agentEnv(), marker),
		TmpDir: filepath.Join(p.Cfg.Worktrees(p.Paths.Root, p.Home), ".tmp", t.ID, fmt.Sprintf("a%d-%s", n, role)),
		OnStart: func(st runner.Started) {
			if err := p.Store.SetAttemptProcess(context.WithoutCancel(ctx), id, st.PID, st.Command, st.RawPath); err != nil {
				mu.Lock()
				startErr = err
				mu.Unlock()
			}
			w := host.StartGroupWatch(st.PID, p.GroupSampleInterval, func(pgid int, since time.Time) {
				// Recorded at once, so crash recovery can reap the group too.
				if err := p.Store.AddAttemptGroup(context.WithoutCancel(ctx), id, pgid, since); err != nil {
					recordWarn.Do(func() {
						p.logf("%s a%d: warning: could not record the worker's process group: %v", t.ID, n, err)
					})
				}
				if p.onGroupSeen != nil {
					p.onGroupSeen(pgid)
				}
			}, func(err error) {
				sampleWarn.Do(func() {
					p.logf("%s a%d: warning: could not sample the worker's process groups: %v", t.ID, n, err)
				})
			})
			mu.Lock()
			watch, rootPID = w, st.PID
			mu.Unlock()
		},
		OnUsage: func(d budget.Usage) {
			mu.Lock()
			defer mu.Unlock()
			spent = spent.Add(d)
			live.offer(spent)
			if exceeded, why := budget.Exceeded(spent, limits, p.Cfg.Budget.Count); exceeded && over == "" {
				over = why
				cancel()
			}
		},
	})
	live.stop()
	groups, since, worker := stopWatch()
	p.reapAttempt(context.WithoutCancel(ctx), t.ID, n, role, marker, groups, since, worker)
	mu.Lock()
	overReason := over
	recErr := startErr
	mu.Unlock()

	status := string(res.Status)
	if overReason != "" && res.Status == runner.StatusOK {
		// The run finished before mill could stop it; keep the work, flag the overrun.
		res.Warnings = append(res.Warnings, "limit crossed as the run finished: "+overReason)
	}
	ar := agentRun{res: res}
	switch {
	case runErr != nil && host.IsHostFailure(runErr):
		status = "error"
		ar.hostFailed = true
		ar.stop = HostReason(runErr.Error())
	case runErr != nil:
		status = "error"
	case res.Status == runner.StatusAuth:
		// Every later agent of this runner would fail the same way: stop the run from starting
		// more of them at once.
		name := p.runnerName(role)
		switch ps := AgentSlotFrom(ctx).(type) {
		case RunnerPauser:
			ps.PauseRunner(name)
		case AgentPauser:
			ps.PauseAgents()
		}
		ar.authExpired = true
		ar.stop = AuthReason(name)
	case res.Status == runner.StatusBudgetExceeded:
		ar.stop = "budget exceeded in attempt " + fmt.Sprint(n) + " (" + string(role) + "): " + res.Error
	case overReason != "" && res.Status != runner.StatusOK:
		status = string(runner.StatusBudgetExceeded)
		ar.stop = fmt.Sprintf("budget exceeded in attempt %d (%s): %s", n, role, overReason)
	case res.Status == runner.StatusRateLimited:
		ar.rateLimited = true
		ar.stop = RateLimitReason(res.LimitType, res.ResetsAt, p.now())
	case res.Status == runner.StatusUnreachable:
		ar.unreachable = true
		ar.stop = UnreachableReason(res.Error)
	case res.Status == runner.StatusError && host.IsHostFailureText(res.Error):
		ar.hostFailed = true
		ar.stop = HostReason(res.Error)
	case res.Status == runner.StatusCancelled && ctx.Err() != nil:
		ar.stop = "interrupted"
	case res.Status == runner.StatusCancelled && errors.Is(rctx.Err(), context.DeadlineExceeded):
		status = "timeout"
		ar.timedOut = true
		ar.stop = fmt.Sprintf("%s timed out after %s in attempt %d", role, timeout, n)
	}

	if span != nil && span.Slept() {
		ar.slept, ar.timedOut = true, false
		failed := runErr == nil && (res.Status == runner.StatusError || ar.stop != "" && status == "timeout")
		if failed && (role == runner.RoleImplementer || role == runner.RoleVerifier) {
			// The machine slept: the run was cut off, not wrong. No attempt counts.
			ar.stop = ""
			ar.res.Status = runner.StatusTransient
			p.logf("%s a%d: the machine slept during the %s run; the attempt is not counted", t.ID, n, role)
		}
	}

	outPath := ""
	var writeErr error
	if len(res.Output) > 0 {
		outPath = filepath.Join(logDir, string(role)+".output.json")
		if err := writeFile(outPath, string(res.Output)); err != nil {
			writeErr = fmt.Errorf("write the output of the %s in attempt %d of %s; make the path writable and run the task again: %w", role, n, t.ID, err)
			outPath = ""
		}
	}
	// Record the attempt even when ctx is done or its output was not written, so spend is never
	// lost and the attempt does not stay running.
	ferr := p.Store.FinishAttempt(context.WithoutCancel(ctx), id, status, res.Usage, res.CostEstimated, outPath, res.RawPath, res.Duration)
	var cpuErr error
	if ferr == nil && res.CPUKnown {
		// An unknown CPU time stays unrecorded: the attempt reads as unknown, never as zero.
		if err := p.Store.SetAttemptCPU(context.WithoutCancel(ctx), id, res.CPU); err != nil {
			cpuErr = fmt.Errorf("record the CPU time of the %s in attempt %d of %s: %w", role, n, t.ID, err)
		}
	}
	if err := errors.Join(writeErr, ferr, cpuErr); err != nil {
		return ar, err
	}
	detail := ""
	if res.Error != "" && res.Status != runner.StatusOK {
		detail = ": " + strx.OneLineMax(res.Error, 160)
	}
	if len(res.Warnings) > 0 {
		detail += " [" + strings.Join(res.Warnings, "; ") + "]"
	}
	p.logf("%s a%d %-9s %s %s %s (%s)%s", t.ID, n, role, p.runlogRunner(role, model), status, fmtUsageEst(res.Usage, res.CostEstimated), p.since(started), detail)
	if runErr != nil && !ar.hostFailed {
		return ar, fmt.Errorf("%s run: %w", role, runErr)
	}
	if recErr != nil {
		return ar, fmt.Errorf("%s run: %w", role, recErr)
	}
	return ar, nil
}

// reapAttempt kills the processes still carrying the attempt's marker, then those started
// since since in the process groups sampled during the attempt that carry the marker or
// descend from it or from the worker, whose pid was rootPID, on every outcome of the run. A
// process in a sampled group that is not the attempt's is left alone. It logs what it killed in one line and records one leftover_killed event; a failure to
// check is logged as a warning and leaves the attempt's outcome alone.
func (p *Pipeline) reapAttempt(ctx context.Context, taskID string, n int, role runner.Role, marker string, groups []int, since time.Time, rootPID int) {
	grace, poll := p.ReapGrace, p.ReapPoll
	if grace == 0 {
		grace = host.ReapGrace
	}
	if poll == 0 {
		poll = host.ReapPoll
	}
	reap := p.reap
	if reap == nil {
		reap = host.ReapMarked
	}
	reapGroups := p.reapGroups
	if reapGroups == nil {
		reapGroups = host.ReapAttemptGroups
	}
	marked, err := reap(marker, grace, poll)
	var grouped []host.Leftover
	var gerr error
	if len(groups) > 0 {
		grouped, gerr = reapGroups(groups, since, marker, rootPID, grace, poll)
	}
	found := host.MergeLeftovers(marked, grouped)
	if len(found) > 0 {
		pids := make([]int, len(found))
		cmds := make([]string, len(found))
		how := make([]string, len(found))
		for i, l := range found {
			pids[i], cmds[i], how[i] = l.PID, l.Command, l.Found
		}
		p.logf("%s a%d: killed %d leftover process(es) started by the attempt: %s", taskID, n, len(found), host.FormatLeftovers(found))
		data := map[string]any{"n": n, "role": string(role), "pids": pids, "commands": cmds, "found": how}
		if _, eerr := p.Store.AppendEvent(ctx, "leftover_killed", "", taskID, data); eerr != nil {
			p.logf("%s a%d: warning: could not record the killed leftover processes: %v", taskID, n, eerr)
		}
	}
	if err != nil {
		p.logf("%s a%d: warning: could not check for leftover processes: %v; stop them by hand", taskID, n, err)
	}
	if gerr != nil {
		p.logf("%s a%d: warning: could not check the worker's process groups for leftover processes: %v; stop them by hand", taskID, n, gerr)
	}
}

// RateLimitReason is the block reason for a run that hit the account's usage limit, e.g.
// "rate limited: the five_hour usage limit was reached; resets at 12:50; run again after that".
func RateLimitReason(limitType string, resetsAt, now time.Time) string {
	what := "a usage limit was reached"
	if limitType != "" {
		what = "the " + limitType + " usage limit was reached"
	}
	if resetsAt.IsZero() {
		return "rate limited: " + what + "; the reset time is unknown; run again later"
	}
	return "rate limited: " + what + "; resets at " + FormatResetTime(resetsAt, now) + "; run again after that"
}

// UnreachableReason is the block reason for a run that could not reach the API, e.g.
// "unreachable: ENOTFOUND; mill resumes once the API and origin can be reached".
func UnreachableReason(err string) string {
	what := strx.OneLineMax(err, 160)
	if what == "" {
		what = "the API could not be reached"
	}
	return "unreachable: " + what + "; mill resumes once the API and origin can be reached"
}

// HostReason is the block reason for a run or git step that failed because the host or the
// machine did not work, e.g. "host: herdr host: ... tab create ...: exit status 1".
func HostReason(err string) string {
	// Longer than other reasons: host errors name long paths before what failed.
	what := strx.OneLineMax(err, 400)
	if what == "" {
		what = "the host failed"
	}
	return "host: " + what
}

// FormatResetTime formats a reset time in local time: "15:04" when it is on the same day as
// now, "Jan 2 15:04" otherwise.
func FormatResetTime(t, now time.Time) string {
	t, now = t.Local(), now.Local()
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return t.Format("15:04")
	}
	return t.Format("Jan 2 15:04")
}

// DefaultLiveUsageInterval is the minimum time between live usage writes for one attempt
// when Pipeline.LiveUsageInterval is zero.
const DefaultLiveUsageInterval = 2 * time.Second

func (p *Pipeline) liveUsageInterval() time.Duration {
	if p.LiveUsageInterval > 0 {
		return p.LiveUsageInterval
	}
	return DefaultLiveUsageInterval
}

// liveUsage writes a running attempt's usage total to the store, at most once per interval,
// from its own goroutine so the agent's usage callback never waits on the database.
type liveUsage struct {
	latest chan budget.Usage // capacity 1: holds the newest unwritten total
	quit   chan struct{}
	done   chan struct{}
	once   sync.Once
}

func (p *Pipeline) startLiveUsage(ctx context.Context, id int64, taskID, model string) *liveUsage {
	l := &liveUsage{latest: make(chan budget.Usage, 1), quit: make(chan struct{}), done: make(chan struct{})}
	wctx := context.WithoutCancel(ctx)
	interval := p.liveUsageInterval()
	after := p.liveUsageAfter
	if after == nil {
		after = time.After
	}
	go func() {
		defer close(l.done)
		warned := false
		for {
			select {
			case <-l.quit:
				return
			case u := <-l.latest:
				est := false
				if usd, ok := price.Estimate(model, u, p.Cfg.Prices); ok {
					u.CostUSD, est = usd, true
				} else {
					u.CostUSD = 0
				}
				if err := p.Store.UpdateAttemptUsage(wctx, id, u, est); err != nil && !warned {
					warned = true
					p.logf("%s: live usage not recorded: %v", taskID, err)
				}
				select {
				case <-l.quit:
					return
				case <-after(interval):
				}
			}
		}
	}()
	return l
}

// offer hands the writer the latest running total without blocking.
func (l *liveUsage) offer(u budget.Usage) {
	select {
	case <-l.latest: // drop the stale total
	default:
	}
	select {
	case l.latest <- u:
	default:
	}
}

// stop ends the writer and waits for any write in flight, so it cannot land after FinishAttempt.
func (l *liveUsage) stop() {
	l.once.Do(func() { close(l.quit) })
	<-l.done
}

// pauseAuth ends the run of t after the login of role's runner expired in attempt n (own) or
// another task's did (the run starts no more agents on that runner). Whatever changed in the worktree is committed so
// the next run builds on it, and the task goes back to pending, not blocked: a later run picks
// it up with its full max_attempts, since each run counts its attempts from the highest one used.
func (p *Pipeline) pauseAuth(ctx context.Context, t store.Task, br *store.Branch, n int, role runner.Role, own bool, out Outcome) (Outcome, error) {
	// The pause is recorded even when ctx is done, so the work and the status are never lost.
	ctx = context.WithoutCancel(ctx)
	name := p.runnerName(role)
	msg := fmt.Sprintf("mill: %s attempt %d paused: the %s login expired\n\nMill-Task: %s\nMill-Attempt: %d\n", t.ID, n, name, t.ID, n)
	head, changed, err := commitWorktree(ctx, br.Worktree, msg)
	if err != nil {
		return out, fmt.Errorf("commit the work of attempt %d before pausing for the expired %s login: %w", n, name, err)
	}
	if changed {
		br.HeadSHA = head
		if err := p.Store.SaveBranch(ctx, *br); err != nil {
			return out, err
		}
	}
	reason := AuthReason(name)
	if err := p.endStatus(ctx, t.ID, store.TaskPending, "", reason); err != nil {
		return out, err
	}
	out.Status, out.Reason = store.TaskPending, reason
	out.AuthExpired, out.AuthRunner = own, ""
	if own {
		out.AuthRunner = name
	}
	return out, nil
}

func (p *Pipeline) block(ctx context.Context, taskID, phase, reason string, out Outcome, err error) (Outcome, error) {
	if err != nil {
		return out, err
	}
	if e := p.endStatus(context.WithoutCancel(ctx), taskID, store.TaskBlocked, phase, reason); e != nil {
		return out, e
	}
	out.Status, out.Reason = store.TaskBlocked, reason
	if out.HostFailed {
		// The block clears once the host works again; the retry costs no attempt.
		c := store.BlockClear{Kind: store.ClearHostWorks, Ref: p.hostName(), Free: true}
		if e := p.Store.SetBlockClear(context.WithoutCancel(ctx), taskID, c); e != nil {
			return out, fmt.Errorf("task %s is blocked, but what clears the block (%s) was not recorded: %w; retry it by hand with `mill task retry %s`", taskID, c.Kind, e, taskID)
		}
		return out, nil
	}
	if out.slept && !out.Unreachable && out.clearGoal == "" && out.budgetRef == "" {
		// The attempt that decided the block ran while the machine slept: the retry costs no attempt.
		c := store.BlockClear{Kind: store.ClearSlept, Free: true}
		if e := p.Store.SetBlockClear(context.WithoutCancel(ctx), taskID, c); e != nil {
			return out, fmt.Errorf("task %s is blocked, but what clears the block (%s) was not recorded: %w; retry it by hand with `mill task retry %s`", taskID, c.Kind, e, taskID)
		}
		return out, nil
	}
	if e := p.recordBlockClear(ctx, taskID, out); e != nil {
		return out, e
	}
	return out, nil
}

// hostName names the host workers run on; "" when the pipeline has none.
func (p *Pipeline) hostName() string {
	if p.Host == nil {
		return ""
	}
	return p.Host.Name()
}

func (p *Pipeline) recordFindings(ctx context.Context, taskID string, n int, f []prompt.Finding) error {
	_, err := p.Store.AppendEvent(ctx, "attempt-findings", "", taskID, map[string]any{"attempt": n, "findings": f})
	return err
}

// uncountedReason returns why attempt n does not count toward max_attempts, or "" when it counts:
// every finding is a verifier finding and none repeats a verifier finding of an earlier attempt.
// A repeated finding is logged. room is false once max_attempts attempts went uncounted.
func (p *Pipeline) uncountedReason(ctx context.Context, taskID string, n int, findings []prompt.Finding, room bool) (string, error) {
	if len(findings) == 0 {
		return "", nil
	}
	for _, f := range findings {
		if f.Source != "verifier" {
			return "", nil
		}
	}
	evs, err := p.Store.TaskEvents(ctx, taskID)
	if err != nil {
		return "", fmt.Errorf("read the earlier findings of %s: %w", taskID, err)
	}
	var earlier []prompt.Finding
	for _, ev := range evs {
		if ev.Kind != "attempt-findings" {
			continue
		}
		var d struct {
			Attempt  int              `json:"attempt"`
			Findings []prompt.Finding `json:"findings"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			return "", fmt.Errorf("read the attempt-findings event %d of %s: %w", ev.Seq, taskID, err)
		}
		if d.Attempt >= n {
			continue
		}
		for _, f := range d.Findings {
			if f.Source == "verifier" {
				earlier = append(earlier, f)
			}
		}
	}
	if rep := findingrepeat.Repeats(findings, earlier); len(rep) > 0 {
		p.logf("%s a%d verdict   counted toward max_attempts: repeats an earlier finding: %s", taskID, n, strx.ShortN(rep[0].Issue, 80))
		return "", nil
	}
	if len(earlier) == 0 || !room {
		return "", nil
	}
	return fmt.Sprintf("all %d verifier finding(s) are new; none repeats a finding of attempts 1-%d", len(findings), n-1), nil
}

// lastFindings returns the findings of the most recent failed attempt (for a retry).
func (p *Pipeline) lastFindings(ctx context.Context, taskID string) ([]prompt.Finding, error) {
	return LastFindings(ctx, p.Store, taskID)
}

// LastFindings returns the findings recorded for a task's most recent failed attempt.
func LastFindings(ctx context.Context, s *store.Store, taskID string) ([]prompt.Finding, error) {
	evs, err := s.TaskEvents(ctx, taskID)
	if err != nil {
		return nil, err
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != "attempt-findings" {
			continue
		}
		var d struct {
			Findings []prompt.Finding `json:"findings"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return nil, err
		}
		return d.Findings, nil
	}
	return nil, nil
}

// EarlierFindings returns the findings each recorded attempt of a task reported, oldest
// attempt first.
func EarlierFindings(ctx context.Context, s *store.Store, taskID string) ([]prompt.AttemptFindings, error) {
	evs, err := s.TaskEvents(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("reading the events of %s for its earlier findings failed: %w; check the mill database and run again", taskID, err)
	}
	var out []prompt.AttemptFindings
	for _, ev := range evs {
		if ev.Kind != "attempt-findings" {
			continue
		}
		var d struct {
			Attempt  int              `json:"attempt"`
			Findings []prompt.Finding `json:"findings"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			return nil, fmt.Errorf("decoding an attempt-findings event of %s failed: %w; the event data is damaged, so restore the mill database or discard the task and run again", taskID, err)
		}
		out = append(out, prompt.AttemptFindings{Attempt: d.Attempt, Findings: d.Findings})
	}
	return out, nil
}

func (p *Pipeline) env(extra []string) []string {
	allow := append(append(append([]string{}, host.DefaultEnvAllow...), p.Cfg.EnvAllow...), extra...)
	return host.AllowEnv(os.Environ(), allow)
}

// agentEnv is the environment of an implementer, verifier or fixer: the allowed variables,
// then the agent_env entries, each replacing an inherited variable of the same name.
func (p *Pipeline) agentEnv() []string {
	env := p.env(p.AgentEnvAllow)
	if len(p.Cfg.AgentEnv) == 0 {
		return env
	}
	set := make(map[string]bool, len(p.Cfg.AgentEnv))
	for _, e := range p.Cfg.AgentEnv {
		name, _, _ := strings.Cut(e, "=")
		set[name] = true
	}
	out := make([]string, 0, len(env)+len(p.Cfg.AgentEnv))
	for _, kv := range env {
		if name, _, _ := strings.Cut(kv, "="); !set[name] {
			out = append(out, kv)
		}
	}
	return append(out, p.Cfg.AgentEnv...)
}

func (p *Pipeline) since(t time.Time) string {
	return p.now().Sub(t).Round(100 * time.Millisecond).String()
}

func gateFindings(g gate.Result) []prompt.Finding {
	if len(g.Commands) == 0 {
		return []prompt.Finding{{Source: "gate", Issue: g.Reason}}
	}
	var f []prompt.Finding
	for _, c := range g.Commands {
		if !c.Passed() && !c.Skipped {
			f = append(f, cmdFinding(c))
		}
	}
	return f
}

// cmdFinding describes one failed gate command. A skipped command is no finding: the task
// check that failed before it is; callers leave skipped commands out.
func cmdFinding(c gate.CmdResult) prompt.Finding {
	what := fmt.Sprintf("exit %d", c.Exit)
	if c.Error != "" {
		what = c.Error
	}
	issue := fmt.Sprintf("`%s` failed (%s)", c.Cmd, what)
	if c.Tail != "" {
		issue += ". Output (last lines):\n" + indent(c.Tail)
	}
	return prompt.Finding{Source: "gate", Issue: issue}
}

func writeFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

func indent(s string) string {
	return "    " + strings.ReplaceAll(s, "\n", "\n    ")
}

// runnerName is the name of the runner that runs role: the role's runner when p.Runner picks
// one per role, else p.Runner's.
func (p *Pipeline) runnerName(role runner.Role) string {
	if br, ok := p.Runner.(*runner.ByRole); ok {
		return br.RunnerFor(role).Name()
	}
	return p.Runner.Name()
}

// NextRunner names the runner of the role the next run of the task starts an agent with: the
// verifier's when the task resumes at the verifier (its gate passed and nothing changed
// since), else the implementer's. A task whose worktree is gone is prepared again and starts
// with the implementer.
func (p *Pipeline) NextRunner(ctx context.Context, taskID string) (string, error) {
	if p.Config != nil {
		return p.snapshot(p.Config()).NextRunner(ctx, taskID)
	}
	impl := p.runnerName(runner.RoleImplementer)
	br, err := p.Store.GetBranch(ctx, taskID)
	if errors.Is(err, store.ErrNotFound) {
		return impl, nil
	}
	if err != nil {
		return "", fmt.Errorf("read the branch of %s to find its next runner: %w", taskID, err)
	}
	if br.Worktree == "" || br.GateSHA == "" || br.GateSHA != br.HeadSHA {
		return impl, nil
	}
	if _, err := os.Stat(br.Worktree); errors.Is(err, os.ErrNotExist) {
		return impl, nil
	}
	t, err := p.Store.GetTask(ctx, taskID)
	if err != nil {
		return "", err
	}
	n, err := p.Store.MaxAttemptN(ctx, taskID)
	if err != nil {
		return "", err
	}
	if n, err = p.resumeAttempt(ctx, taskID, n); err != nil {
		return "", err
	}
	if _, ok, err := p.resumeGate(ctx, t, br, n); err != nil {
		return "", fmt.Errorf("find the next runner of %s: %w", taskID, err)
	} else if ok {
		return p.runnerName(runner.RoleVerifier), nil
	}
	return impl, nil
}

// runlogRunner names the runner and model of an attempt's role for the run log: the model
// alone when the role's runner is claude, else "<runner>:<model>" ("<runner>" when the model
// is empty).
func (p *Pipeline) runlogRunner(role runner.Role, model string) string {
	name := p.runnerName(role)
	if model == "" {
		return name
	}
	if name == "claude" {
		return model
	}
	return name + ":" + model
}

func fmtUsage(u budget.Usage) string { return fmtUsageEst(u, false) }

// fmtUsageEst formats usage, marking an estimated cost with "~".
func fmtUsageEst(u budget.Usage, estimated bool) string {
	mark := ""
	if estimated {
		mark = "~"
	}
	return fmt.Sprintf("%s tok, %s$%.2f", fmtTokens(u.Tokens(budget.CountBillable)), mark, u.CostUSD)
}

func fmtLimits(l budget.Limits) string {
	var parts []string
	if l.Tokens > 0 {
		parts = append(parts, fmtTokens(l.Tokens)+" tok")
	}
	if l.USD > 0 {
		parts = append(parts, fmt.Sprintf("$%.2f", l.USD))
	}
	if len(parts) == 0 {
		return "unlimited"
	}
	return strings.Join(parts, " / ")
}

func fmtTokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

// siblings lists the other tasks of t's goal for the verifier prompt; nil for a standalone task.
func (p *Pipeline) siblings(ctx context.Context, t store.Task) ([]prompt.SiblingTask, error) {
	goal, _ := store.SplitTaskID(t.ID)
	if goal == "" {
		return nil, nil
	}
	tasks, err := p.Store.GoalTasks(ctx, goal)
	if err != nil {
		return nil, fmt.Errorf("list the tasks of goal %s for the verifier of %s: %w", goal, t.ID, err)
	}
	var out []prompt.SiblingTask
	for _, s := range tasks {
		if s.ID == t.ID {
			continue
		}
		out = append(out, prompt.SiblingTask{ID: s.ID, Title: s.Title, Owns: s.Owns, Summary: specSummary(s.Spec.Spec)})
	}
	return out, nil
}

// siblingFiles lists, for the implementer prompt, the owns of the other tasks of t's goal that
// are neither landed nor dropped, without the patterns t owns too; nil for a standalone task.
// Unlike siblingOwners it includes the tasks that depend on t and those t depends on.
func (p *Pipeline) siblingFiles(ctx context.Context, t store.Task) ([]prompt.SiblingTask, error) {
	if t.GoalID == "" {
		return nil, nil
	}
	tasks, err := p.Store.GoalTasks(ctx, t.GoalID)
	if err != nil {
		return nil, fmt.Errorf("list the tasks of goal %s for the implementer of %s: %w", t.GoalID, t.ID, err)
	}
	var out []prompt.SiblingTask
	for _, s := range tasks {
		if s.ID == t.ID || s.Status == store.TaskLanded || s.Status == store.TaskDropped {
			continue
		}
		var owns []string
		for _, o := range s.Owns {
			literal := !strings.ContainsAny(o, `*?[\`)
			if slices.Contains(t.Owns, o) || (literal && ownsFile(t, o)) {
				continue
			}
			owns = append(owns, o)
		}
		if len(owns) > 0 {
			out = append(out, prompt.SiblingTask{ID: s.ID, Owns: owns})
		}
	}
	return out, nil
}

// specSummary is the first sentence of a spec, cut to at most 120 characters.
func specSummary(spec string) string {
	s := strings.Join(strings.Fields(spec), " ")
	if i := strings.Index(s, ". "); i >= 0 {
		s = s[:i+1]
	}
	if r := []rune(s); len(r) > 120 {
		s = string(r[:120])
	}
	return s
}

// commitWorktree commits every change in the task worktree wt with msg while holding the
// worktree (gitx.LockWorktree; a ctx that already holds it re-enters). It returns the new head
// and true, or false when there was nothing to commit.
func commitWorktree(ctx context.Context, wt, msg string) (string, bool, error) {
	lctx, unlock, err := gitx.LockWorktree(ctx, wt)
	if err != nil {
		return "", false, err
	}
	defer unlock()
	changed, err := gitx.HasChanges(lctx, wt)
	if err != nil || !changed {
		return "", false, err
	}
	head, err := gitx.CommitAll(lctx, wt, msg)
	if err != nil {
		return "", false, err
	}
	return head, true, nil
}
