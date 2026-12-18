package pipeline

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// reserveSlot is one task's hold on a shared pool of agent slots.
type reserveSlot struct {
	pool chan struct{}
	held bool
}

func (s *reserveSlot) Acquire(ctx context.Context) error {
	if s.held {
		return nil
	}
	select {
	case s.pool <- struct{}{}:
		s.held = true
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *reserveSlot) Release() {
	if s.held {
		s.held = false
		<-s.pool
	}
}

// reserveRunner calls after with each agent run that ended, before the pipeline sees it.
type reserveRunner struct {
	inner runner.Runner
	after func(ctx context.Context, req runner.Request)
}

func (r *reserveRunner) Name() string { return "fake" }
func (r *reserveRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	res, err := r.inner.Run(ctx, req)
	r.after(ctx, req)
	return res, err
}

// reserveSetup is a goal of tasks g1/a, g1/b and g1/c whose agents play script, with 2 USD
// for an attempt, 0.2 for a verifier and 3 for the goal.
func reserveSetup(t *testing.T, script map[string]runner.Script) *env {
	t.Helper()
	e := setup(t, "true", runner.Script{}, func(c *config.Config) {
		c.Budget.Attempt = budget.Limits{USD: 2}
		c.Budget.Size = nil
		c.Budget.VerifierShare = 0.1
		c.Budget.Goal = budget.Limits{USD: 3}
		c.MaxParallelGates = 3
	})
	e.fake = runner.NewFake(runner.FakeScript{Tasks: script})
	e.p.Runner = e.fake
	e.p.BudgetPoll, e.p.GateSlotPoll = time.Millisecond, time.Millisecond
	e.goal(t, []string{}, []string{}, []string{})
	return e
}

// reservePass is a task that passes at its first attempt, whose implementer costs usd.
func reservePass(file string, usd float64) runner.Script {
	return runner.Script{
		runner.RoleImplementer: {impl(map[string]string{file: "x\n"}, budget.Usage{CostUSD: usd})},
		runner.RoleVerifier:    {verdict("pass")},
	}
}

// reserveHold starts an attempt of task id that reserves usd; the returned func ends it
// having spent some.
func reserveHold(t *testing.T, e *env, id string, usd float64) func(spent float64) {
	t.Helper()
	ctx := context.Background()
	d, err := e.p.Store.StartAttemptInBudget(ctx, store.BudgetStart{TaskID: id, N: 1, Role: store.RoleImplementer,
		Origin: store.OriginRun, Limits: budget.Limits{USD: usd}, Count: budget.CountBillable})
	if err != nil || d.AttemptID == 0 {
		t.Errorf("hold budget: %+v, %v", d, err)
	}
	return func(spent float64) {
		if err := e.p.Store.FinishAttempt(ctx, d.AttemptID, "ok", budget.Usage{CostUSD: spent}, false, "", ""); err != nil {
			t.Error(err)
		}
	}
}

func reserveCalls(e *env, id string, role runner.Role) int {
	n := 0
	for _, c := range e.fake.Calls() {
		if c.TaskID == id && c.Role == role {
			n++
		}
	}
	return n
}

// reserveTwoTasks runs a, whose implementer spends usd, and b while a's agent runs, checks
// how b waits, lets a go on and returns how both ended.
func reserveTwoTasks(t *testing.T, usd float64) (e *env, a, b gateSlotPipelineResult) {
	t.Helper()
	ctx := context.Background()
	e = reserveSetup(t, map[string]runner.Script{"g1/a": reservePass("a.txt", usd), "g1/b": reservePass("b.txt", 0.1)})
	running, goOn := make(chan struct{}), make(chan struct{})
	e.p.Runner = &reserveRunner{inner: e.fake, after: func(_ context.Context, req runner.Request) {
		if req.TaskID == "g1/a" && req.Role == runner.RoleImplementer {
			close(running)
			<-goOn
		}
	}}
	pool := make(chan struct{}, 2)
	slots := []*reserveSlot{{pool: pool}, {pool: pool}}
	for _, s := range slots {
		if err := s.Acquire(ctx); err != nil {
			t.Fatal(err)
		}
	}
	doneA := gateSlotPipelineStart(e, WithAgentSlot(ctx, slots[0]), "g1/a")
	<-running
	doneB := gateSlotPipelineStart(e, WithAgentSlot(ctx, slots[1]), "g1/b")
	gateSlotPipelineWaitPhase(t, e, "g1/b", store.PhaseBudgetWait)
	if len(pool) != 1 {
		t.Errorf("%d agent slots are held during the wait, want only a's", len(pool))
	}
	tk, err := e.p.Store.GetTask(ctx, "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	if want := "waiting for the goal budget: spent $0.00 of $3.00, running attempts may use $2.00"; tk.Reason != want {
		t.Errorf("reason = %q, want %q", tk.Reason, want)
	}
	if n := reserveCalls(e, "g1/b", runner.RoleImplementer); n != 0 {
		t.Errorf("b ran %d agents while it waits", n)
	}
	close(goOn)
	a, b = gateSlotPipelineWait(t, doneA), gateSlotPipelineWait(t, doneB)
	if n := strings.Count(e.out.String(), "g1/b a1 waiting for the goal budget"); n != 1 {
		t.Errorf("the wait is logged %d times, want once:\n%s", n, e.out)
	}
	return e, a, b
}

func TestGoalBudgetWaitEndsWhenTheOtherTaskUsedLess(t *testing.T) {
	t.Parallel()
	e, a, b := reserveTwoTasks(t, 0.1)
	for _, r := range []gateSlotPipelineResult{a, b} {
		if r.err != nil || r.out.Status != store.TaskVerified || r.out.Attempts != 1 {
			t.Fatalf("outcome = %+v, %v\n%s", r.out, r.err, e.out)
		}
	}
	if n := reserveCalls(e, "g1/b", runner.RoleImplementer); n != 1 {
		t.Fatalf("b's implementer ran %d times, want once", n)
	}
}

func TestGoalBudgetWaitBlocksWhenTheOtherTaskUsedItAll(t *testing.T) {
	t.Parallel()
	e, a, b := reserveTwoTasks(t, 1.9)
	if a.err != nil || a.out.Status != store.TaskVerified {
		t.Fatalf("a = %+v, %v\n%s", a.out, a.err, e.out)
	}
	if b.err != nil || b.out.Status != store.TaskBlocked || b.out.Attempts != 0 ||
		!strings.HasPrefix(b.out.Reason, "goal budget exhausted for g1: spent ") {
		t.Fatalf("b = %+v, %v\n%s", b.out, b.err, e.out)
	}
	if n := reserveCalls(e, "g1/b", runner.RoleImplementer); n != 0 {
		t.Fatalf("b's implementer ran %d times", n)
	}
}

func TestGoalBudgetWaitOfTwoTasksDoesNotDeadlock(t *testing.T) {
	t.Parallel()
	for spent, want := range map[float64]string{0.1: store.TaskVerified, 2.5: store.TaskBlocked} {
		e := reserveSetup(t, map[string]runner.Script{"g1/a": reservePass("a.txt", 0.1), "g1/b": reservePass("b.txt", 0.1)})
		end := reserveHold(t, e, "g1/c", 2)
		var runs []chan gateSlotPipelineResult
		pool := make(chan struct{}, 1)
		for _, id := range []string{"g1/a", "g1/b"} {
			slot, done := &reserveSlot{pool: pool}, make(chan gateSlotPipelineResult, 1)
			go func() {
				// As the scheduler does, the slot is freed when the run ends.
				defer slot.Release()
				out, err := e.p.Run(WithAgentSlot(context.Background(), slot), id)
				done <- gateSlotPipelineResult{out, err}
			}()
			runs = append(runs, done)
			gateSlotPipelineWaitPhase(t, e, id, store.PhaseBudgetWait)
		}
		end(spent)
		for _, done := range runs {
			if r := gateSlotPipelineWait(t, done); r.err != nil || r.out.Status != want {
				t.Fatalf("spent %v: outcome = %+v, %v; want %s\n%s", spent, r.out, r.err, want, e.out)
			}
		}
	}
}

func TestGoalBudgetWaitInterruptedBeforeImplementer(t *testing.T) {
	t.Parallel()
	e := reserveSetup(t, map[string]runner.Script{"g1/b": reservePass("b.txt", 0.1)})
	end := reserveHold(t, e, "g1/a", 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := gateSlotPipelineStart(e, ctx, "g1/b")
	gateSlotPipelineWaitPhase(t, e, "g1/b", store.PhaseBudgetWait)
	cancel()
	r := gateSlotPipelineWait(t, done)
	tk, err := e.p.Store.GetTask(context.Background(), "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	if r.err != nil || r.out.Reason != "interrupted" || r.out.Attempts != 0 || tk.Status != store.TaskBlocked || tk.Phase != store.PhaseImplement {
		t.Fatalf("outcome = %+v, %v; task %s in %q\n%s", r.out, r.err, tk.Status, tk.Phase, e.out)
	}
	end(0.1)
	if out := e.run(t, "g1/b"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
}

func TestGoalBudgetWaitInterruptedBeforeVerifierResumesThere(t *testing.T) {
	t.Parallel()
	e := reserveSetup(t, map[string]runner.Script{"g1/b": reservePass("b.txt", 0.1)})
	var end func(float64)
	e.p.Runner = &reserveRunner{inner: e.fake, after: func(_ context.Context, req runner.Request) {
		if req.Role == runner.RoleImplementer {
			end = reserveHold(t, e, "g1/a", 2.9)
		}
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := gateSlotPipelineStart(e, ctx, "g1/b")
	gateSlotPipelineWaitPhase(t, e, "g1/b", store.PhaseBudgetWait)
	cancel()
	r := gateSlotPipelineWait(t, done)
	tk, err := e.p.Store.GetTask(context.Background(), "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	if r.err != nil || r.out.Reason != "interrupted" || tk.Status != store.TaskBlocked || tk.Phase != store.PhaseVerify {
		t.Fatalf("outcome = %+v, %v; task %s in %q\n%s", r.out, r.err, tk.Status, tk.Phase, e.out)
	}
	end(0.1)
	if out := e.run(t, "g1/b"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if i, v := reserveCalls(e, "g1/b", runner.RoleImplementer), reserveCalls(e, "g1/b", runner.RoleVerifier); i != 1 || v != 1 {
		t.Fatalf("implementer ran %d times and verifier %d, want once each", i, v)
	}
}

func TestGoalBudgetWaitOutsideARunKeepsTheTaskStatus(t *testing.T) {
	t.Parallel()
	s := reservePass("b.txt", 0.1)
	s[runner.RoleVerifier] = append(s[runner.RoleVerifier], verdict("pass"))
	e := reserveSetup(t, map[string]runner.Script{"g1/b": s})
	if out := e.run(t, "g1/b"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	end := reserveHold(t, e, "g1/a", 2.9)
	ctx := context.Background()
	done := make(chan error, 1)
	go func() {
		_, _, err := e.p.Verify(ctx, "g1/b")
		done <- err
	}()
	get := func() store.Task {
		tk, err := e.p.Store.GetTask(ctx, "g1/b")
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	testenv.Eventually(t, "the verifier to wait for the budget", func() bool { return get().Phase == store.PhaseBudgetWait })
	end(0.1)
	if err := testenv.Receive(t, "the verification to end", done); err != nil {
		t.Fatal(err)
	}
	if tk := get(); tk.Status != store.TaskVerified || tk.Phase != "" || tk.Reason != "" {
		t.Fatalf("task = %s in %q: %q, want verified as before", tk.Status, tk.Phase, tk.Reason)
	}
}

func TestBudgetBlockReasonBeginsWithWhatFailed(t *testing.T) {
	t.Parallel()
	spend := budget.Usage{CostUSD: 0.4}
	file := func(name string) runner.Step { return impl(map[string]string{name: "x\n"}, spend) }
	for _, tc := range []struct {
		name  string
		check string
		limit float64
		impl  []runner.Step
		ver   []runner.Step
		want  string // how the reason begins, before the budget text
		what  string // what the task budget cannot cover
	}{
		{"gate", "false", 0.6, []runner.Step{file("a.txt")}, nil, "the gate failed attempt 1; ", "another attempt"},
		{"verifier", "true", 0.8, []runner.Step{file("a.txt")}, []runner.Step{verdict("fail", "wrong")}, "the verifier failed attempt 1; ", "another attempt"},
		{"owns", "true", 0.6, []runner.Step{file("z.txt")}, nil, "the owns check failed attempt 1; ", "another attempt"},
		{"no attempt", "true", 0.3, nil, nil, "", "another attempt"},
		{"last attempt passed", "test -f a.txt", 1, []runner.Step{file("z.txt"), file("a.txt")}, nil, "", "the verifier"},
	} {
		for _, key := range []string{"task", "goal"} {
			t.Run(tc.name+" "+key, func(t *testing.T) {
				t.Parallel()
				limits := stepBudgets(tc.limit, 0)
				if key == "goal" {
					limits = stepBudgets(0, tc.limit)
				}
				e := setup(t, tc.check, runner.Script{runner.RoleImplementer: tc.impl, runner.RoleVerifier: tc.ver}, func(c *config.Config) {
					limits(c)
					if tc.name == "owns" {
						c.OwnsPolicy = "enforce"
					}
				})
				if tc.name == "owns" {
					e.ownsGoal(t)
				} else {
					e.goal(t, nil)
				}
				out := e.run(t, "g1/a")
				want := tc.want + "task budget cannot cover " + tc.what + ": spent "
				if key == "goal" {
					want = tc.want + "goal budget exhausted for g1: spent "
				}
				suffix := "; run `mill task grant g1/a` or press b on it in the dashboard to grant one more attempt"
				if key == "goal" {
					suffix = "; raise [budget.goal] in .mill/config.toml (a task grant does not raise the goal budget)"
				}
				if out.Status != store.TaskBlocked || !strings.HasPrefix(out.Reason, want) || !strings.HasSuffix(out.Reason, suffix) {
					t.Fatalf("outcome = %+v, want a reason that begins %q\n%s", out, want, e.out)
				}
			})
		}
	}
}
