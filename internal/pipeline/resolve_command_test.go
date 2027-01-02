package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// prcQueued returns the queued and running agent commands.
func prcQueued(t *testing.T, e *env) []store.Command {
	t.Helper()
	cmds, err := e.p.Store.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []store.Command
	for _, c := range cmds {
		if c.Kind == store.CommandAgent {
			out = append(out, c)
		}
	}
	return out
}

// prcEnded returns the last ended agent command of task id and checks its input and that no
// agent command is left in the queue.
func prcEnded(t *testing.T, e *env, id string, want agentcmd.Input) store.Command {
	t.Helper()
	c, ok, err := e.p.Store.LatestEndedCommand(context.Background(), store.CommandAgent, id)
	if err != nil || !ok {
		t.Fatalf("no ended agent command of %s: %v\n%s", id, err, e.out)
	}
	if in, err := agentcmd.ParseInput(c); err != nil || in != want {
		t.Errorf("input = %+v, %v; want %+v", in, err, want)
	}
	if q := prcQueued(t, e); len(q) != 0 {
		t.Errorf("agent commands left in the queue: %+v", q)
	}
	return c
}

// prcAttempts returns the attempts of task id as "role status", none of which may still run.
func prcAttempts(t *testing.T, e *env, id string) []string {
	t.Helper()
	as, err := e.p.Store.Attempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, a := range as {
		if a.Status == store.AttemptRunning {
			t.Errorf("attempt %d %s is left running", a.N, a.Role)
		}
		out = append(out, a.Role+" "+a.Status)
	}
	return out
}

// prcResolved is how a Resolve ended.
type prcResolved struct {
	out AgentOutcome
	err error
}

// prcResolve starts Resolve on task id; the End is closed when it returns.
func prcResolve(t *testing.T, e *env, ctx context.Context, id string) (<-chan prcResolved, testenv.End) {
	done, ended := make(chan prcResolved, 1), make(chan struct{})
	dir := t.TempDir()
	go func() {
		defer close(ended)
		out, err := e.p.Resolve(ctx, id, resolverInput(), dir)
		done <- prcResolved{out, err}
	}()
	return done, testenv.End{What: "Resolve", C: ended}
}

// prcWaitSetup is a goal whose task g1/b has a phase and reason and whose resolver has to wait
// for the attempt of g1/a; the returned func ends that attempt.
func prcWaitSetup(t *testing.T) (*env, func(spent float64)) {
	t.Helper()
	e := reserveSetup(t, map[string]runner.Script{"g1/b": {runner.RoleResolver: {resolved()}}})
	if err := e.p.Store.SetTaskStatus(context.Background(), "g1/b", store.TaskPending, store.PhasePrepare, "stopped on conflicts"); err != nil {
		t.Fatal(err)
	}
	return e, reserveHold(t, e, "g1/a", 2)
}

func prcWaitBudget(t *testing.T, e *env, end testenv.End) {
	t.Helper()
	testenv.EventuallyUntil(t, "g1/b to wait for the budget", func() bool {
		return e.storedTask(t, "g1/b").Phase == store.PhaseBudgetWait
	}, end)
}

func prcWantRestored(t *testing.T, e *env) {
	t.Helper()
	if tk := e.storedTask(t, "g1/b"); tk.Status != store.TaskPending || tk.Phase != store.PhasePrepare || tk.Reason != "stopped on conflicts" {
		t.Errorf("task = %s in %q: %q, want its phase and reason back", tk.Status, tk.Phase, tk.Reason)
	}
}

func TestResolveCommandEndsDoneWithTheOutputPath(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{runner.RoleResolver: {resolved()}}, nil)
	e.task(t, "keep")
	out, err := e.p.Resolve(context.Background(), "keep", resolverInput(), t.TempDir())
	if err != nil || out.Output.Summary != "kept both" {
		t.Fatalf("Resolve = %+v, %v\n%s", out, err, e.out)
	}
	c := prcEnded(t, e, "keep", agentcmd.Input{Task: "keep", Attempt: 1, Role: "resolver"})
	if want := filepath.Join(e.p.Paths.Runs, "keep", "a1", "resolver.output.json"); c.State != store.CommandDone || c.ResultRef != want {
		t.Fatalf("command = %s with result %q, want done with %q", c.State, c.ResultRef, want)
	}
	if data, err := os.ReadFile(c.ResultRef); err != nil || !strings.Contains(string(data), "kept both") {
		t.Fatalf("result = %q, %v", data, err)
	}
}

func TestResolveCommandEndsFailedWithWhatStoppedTheAgent(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		steps []runner.Step
		want  string
	}{
		"agent error":   {[]runner.Step{{Error: "agent crashed"}}, "agent crashed"},
		"expired login": {[]runner.Step{{AuthError: "401"}}, AuthReason("fake")},
		"runner error":  {nil, "no scripted step left"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := setup(t, "true", runner.Script{runner.RoleResolver: tc.steps}, nil)
			e.task(t, "keep")
			out, err := e.p.Resolve(context.Background(), "keep", resolverInput(), t.TempDir())
			if (err != nil) != (tc.steps == nil) {
				t.Fatalf("Resolve = %+v, %v", out, err)
			}
			c := prcEnded(t, e, "keep", agentcmd.Input{Task: "keep", Attempt: 1, Role: "resolver"})
			if c.State != store.CommandFailed || !strings.Contains(c.Outcome, tc.want) {
				t.Errorf("command = %s: %q, want failed with %q", c.State, c.Outcome, tc.want)
			}
			prcAttempts(t, e, "keep")
		})
	}
}

func TestResolveCommandIsQueuedWhileItWaitsForTheBudget(t *testing.T) {
	t.Parallel()
	e, end := prcWaitSetup(t)
	pool := make(chan struct{}, 1)
	slot := &reserveSlot{pool: pool}
	if err := slot.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	held := 0
	e.p.Runner = &reserveRunner{inner: e.fake, after: func(context.Context, runner.Request) {
		held = len(pool)
		prcWantRestored(t, e)
	}}
	done, ended := prcResolve(t, e, WithAgentSlot(context.Background(), slot), "g1/b")
	prcWaitBudget(t, e, ended)
	if q := prcQueued(t, e); len(q) != 1 || q[0].State != store.CommandQueued || q[0].TaskID != "g1/b" || q[0].Priority != 0 {
		t.Errorf("agent commands during the wait = %+v, want one queued", q)
	}
	if want := "waiting for the goal budget: spent $0.00 of $3.00, running attempts may use $2.00"; e.storedTask(t, "g1/b").Reason != want {
		t.Errorf("reason = %q, want %q", e.storedTask(t, "g1/b").Reason, want)
	}
	if len(pool) != 0 {
		t.Error("the agent slot is held during the wait")
	}
	end(0.1)
	r := testenv.ReceiveUntil(t, "the resolver to end", done, ended)
	if r.err != nil || r.out.Stop != "" || r.out.Output.Summary != "kept both" {
		t.Fatalf("Resolve = %+v, %v\n%s", r.out, r.err, e.out)
	}
	if held != 1 {
		t.Error("the agent ran without the agent slot")
	}
	prcWantRestored(t, e)
	if c := prcEnded(t, e, "g1/b", agentcmd.Input{Task: "g1/b", Attempt: 1, Role: "resolver"}); c.State != store.CommandDone {
		t.Errorf("command = %s: %s, want done", c.State, c.Outcome)
	}
}

func TestResolveCommandInterruptedDuringTheBudgetWaitStops(t *testing.T) {
	t.Parallel()
	e, _ := prcWaitSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done, ended := prcResolve(t, e, ctx, "g1/b")
	prcWaitBudget(t, e, ended)
	cancel()
	r := testenv.ReceiveUntil(t, "the resolver to end", done, ended)
	if r.err != nil || r.out.Stop != "interrupted" || len(e.fake.Calls()) != 0 {
		t.Fatalf("Resolve = %+v, %v; %d agents ran", r.out, r.err, len(e.fake.Calls()))
	}
	prcWantRestored(t, e)
	if as := prcAttempts(t, e, "g1/b"); len(as) != 0 {
		t.Errorf("attempts = %v, want none", as)
	}
}

func TestResolveCommandInterruptedWhileTheAgentRunsStops(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{runner.RoleResolver: {resolved()}}, nil)
	e.task(t, "keep")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.p.Runner = prcCancelRunner{e.fake, cancel}
	out, err := e.p.Resolve(ctx, "keep", resolverInput(), t.TempDir())
	if err != nil || out.Stop != "interrupted" {
		t.Fatalf("Resolve = %+v, %v", out, err)
	}
	c := prcEnded(t, e, "keep", agentcmd.Input{Task: "keep", Attempt: 1, Role: "resolver"})
	if c.State != store.CommandFailed || c.Outcome != agentcmd.Interrupted {
		t.Errorf("command = %s: %q, want failed as interrupted", c.State, c.Outcome)
	}
	wantList(t, "attempts", prcAttempts(t, e, "keep"), "resolver cancelled")
}

// prcCancelRunner ends the caller's context as its agent starts.
type prcCancelRunner struct {
	runner.Runner
	cancel func()
}

func (r prcCancelRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	r.cancel()
	return r.Runner.Run(ctx, req)
}

// prcPausedSlot is an agent slot of a run that starts no more agents.
type prcPausedSlot struct{}

func (prcPausedSlot) Acquire(context.Context) error { return ErrAgentsPaused }
func (prcPausedSlot) Release()                      {}

func TestResolveCommandStopsWhenTheAgentsArePausedDuringTheWait(t *testing.T) {
	t.Parallel()
	e, end := prcWaitSetup(t)
	done, ended := prcResolve(t, e, WithAgentSlot(context.Background(), prcPausedSlot{}), "g1/b")
	prcWaitBudget(t, e, ended)
	end(0.1)
	r := testenv.ReceiveUntil(t, "the resolver to end", done, ended)
	if r.err != nil || r.out.Stop != AuthReason("fake") || len(e.fake.Calls()) != 0 {
		t.Fatalf("Resolve = %+v, %v; %d agents ran", r.out, r.err, len(e.fake.Calls()))
	}
	prcWantRestored(t, e)
}

func TestResolveCommandOfAnExhaustedBudgetReturnsTheBudget(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ ref, stop string }{
		"task": {"g1/a", "task budget cannot cover another attempt: spent "},
		"goal": {"g1", "goal budget exhausted for g1: spent "},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := setup(t, "true", runner.Script{}, func(c *config.Config) {
				c.Budget.Attempt, c.Budget.Size = budget.Limits{USD: 0.5}, nil
				if name == "task" {
					c.Budget.Task = budget.Limits{USD: 0.1}
				} else {
					c.Budget.Goal = budget.Limits{USD: 0.1}
				}
			})
			e.goal(t, nil)
			out, err := e.p.Resolve(context.Background(), "g1/a", resolverInput(), t.TempDir())
			if err != nil || !strings.HasPrefix(out.Stop, tc.stop) || out.BudgetRef != tc.ref {
				t.Fatalf("Resolve = %+v, %v; want the budget of %s", out, err, tc.ref)
			}
			if as := prcAttempts(t, e, "g1/a"); len(as) != 0 {
				t.Errorf("attempts = %v, want none", as)
			}
			c := prcEnded(t, e, "g1/a", agentcmd.Input{Task: "g1/a", Attempt: 1, Role: "resolver"})
			if c.State != store.CommandFailed || c.Outcome != out.Stop {
				t.Errorf("command = %s: %q, want failed with the stop", c.State, c.Outcome)
			}
		})
	}
}

func TestResolveCommandBlocksWhenTheAwaitedAttemptUsedTheBudget(t *testing.T) {
	t.Parallel()
	e, end := prcWaitSetup(t)
	done, ended := prcResolve(t, e, context.Background(), "g1/b")
	prcWaitBudget(t, e, ended)
	end(1.9)
	r := testenv.ReceiveUntil(t, "the resolver to end", done, ended)
	if r.err != nil || r.out.BudgetRef != "g1" || !strings.HasPrefix(r.out.Stop, "goal budget exhausted for g1: spent ") {
		t.Fatalf("Resolve = %+v, %v", r.out, r.err)
	}
	prcWantRestored(t, e)
	if as := prcAttempts(t, e, "g1/b"); len(as) != 0 {
		t.Errorf("attempts = %v, want none", as)
	}
}

// prcVerified is a task that ran to verified and whose verifier then plays again.
func prcVerified(t *testing.T, again runner.Step) *env {
	t.Helper()
	e := setup(t, "true", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass"), again},
	}, nil)
	e.p.GateAwaitPoll = time.Millisecond
	e.task(t, "keep")
	if out := e.run(t, "keep"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	return e
}

func TestVerifyHeadCommandRecordsTheVerdict(t *testing.T) {
	t.Parallel()
	e := prcVerified(t, verdict("fail", "lost the greeting"))
	v, stop, err := e.p.VerifyHead(context.Background(), "keep")
	if err != nil || stop != (VerifyStop{}) || v.Verdict != "fail" {
		t.Fatalf("VerifyHead = %+v, %+v, %v\n%s", v, stop, err, e.out)
	}
	c := prcEnded(t, e, "keep", agentcmd.Input{Task: "keep", Attempt: 2, Role: "verifier"})
	if want := filepath.Join(e.p.Paths.Runs, "keep", "a2", "verifier.output.json"); c.State != store.CommandDone || c.ResultRef != want {
		t.Errorf("command = %s with result %q, want done with %q", c.State, c.ResultRef, want)
	}
	evs := e.events(t, "keep", "task-verdict")
	if len(evs) != 2 || evs[1]["attempt"] != float64(2) || evs[1]["head"] != e.branchHead(t, "keep") {
		t.Fatalf("task-verdict events = %+v", evs)
	}
	if got, ok := evs[1]["verdict"].(map[string]any); !ok || got["verdict"] != "fail" {
		t.Errorf("recorded verdict = %+v", evs[1]["verdict"])
	}
}

func TestVerifyHeadCommandWhoseInputCannotBeBuiltEndsTheAttempt(t *testing.T) {
	t.Parallel()
	e := prcVerified(t, verdict("pass"))
	// A file where the attempt's log directory belongs: its diff cannot be written.
	if err := os.WriteFile(filepath.Join(e.p.Paths.Runs, "keep", "a2"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.p.VerifyHead(context.Background(), "keep"); err == nil {
		t.Fatal("VerifyHead succeeded without its diff")
	}
	if as := prcAttempts(t, e, "keep"); len(as) != 3 || as[2] != "verifier error" {
		t.Errorf("attempts = %v, want the verifier's ended as error", as)
	}
	c := prcEnded(t, e, "keep", agentcmd.Input{Task: "keep", Attempt: 2, Role: "verifier"})
	if c.State != store.CommandFailed || c.Outcome == "" {
		t.Errorf("command = %s: %q, want failed with the error", c.State, c.Outcome)
	}
}
