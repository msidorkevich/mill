package pipeline

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/sleepwatch"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// sleepClock is an injected clock whose wall clock can jump ahead while the monotonic clock
// stands still, as when the machine sleeps.
type sleepClock struct {
	mu   sync.Mutex
	jump time.Duration
}

func (c *sleepClock) sleep() {
	c.mu.Lock()
	c.jump += time.Hour
	c.mu.Unlock()
}

func (c *sleepClock) read() sleepwatch.Reading {
	c.mu.Lock()
	defer c.mu.Unlock()
	return sleepwatch.Reading{Wall: time.Unix(1000, 0).Add(c.jump)}
}

// sleepRunner runs its first implementer call as first, which may leave it to the fake (it
// returns false), then delegates to the fake. With every set, all implementer calls run as first.
type sleepRunner struct {
	fake  *runner.Fake
	first func(ctx context.Context) (runner.Result, bool)
	every bool
	mu    sync.Mutex
	done  bool
}

func (r *sleepRunner) Name() string { return r.fake.Name() }

func (r *sleepRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	r.mu.Lock()
	first := (r.every || !r.done) && req.Role == runner.RoleImplementer
	r.done = r.done || first
	r.mu.Unlock()
	if first {
		if res, handled := r.first(ctx); handled {
			return res, nil
		}
	}
	return r.fake.Run(ctx, req)
}

// sleepEnv sets up task t1 whose first implementer run is first; the machine sleeps when
// first calls the clock's sleep.
func sleepEnv(t *testing.T, script runner.Script, maxAttempts int, first func(c *sleepClock, e *env) func(context.Context) (runner.Result, bool)) *env {
	t.Helper()
	e := setup(t, "test -f hello.txt", script, func(cfg *config.Config) {
		cfg.MaxAttempts = maxAttempts
		cfg.Runner.AttemptTimeout = config.Duration{Duration: testenv.HangLimit(t)}
	})
	clk := &sleepClock{}
	e.p.Sleep = &sleepwatch.Watch{Clock: clk.read}
	e.p.Runner = &sleepRunner{fake: e.fake, first: first(clk, e)}
	e.task(t, "t1")
	return e
}

// shortTimeout makes the first attempt time out soon; timeoutRun lifts it again.
func shortTimeout(e *env) {
	e.p.Cfg.Runner.AttemptTimeout = config.Duration{Duration: 20 * time.Millisecond}
}

// timeoutRun waits for the attempt timeout, however late it comes, calls during, and then
// lifts the short timeout so later runs cannot time out.
func timeoutRun(t *testing.T, e *env, during func()) func(context.Context) (runner.Result, bool) {
	return func(ctx context.Context) (runner.Result, bool) {
		<-ctx.Done()
		during()
		e.p.Cfg.Runner.AttemptTimeout = config.Duration{Duration: testenv.HangLimit(t)}
		return runner.Result{Status: runner.StatusCancelled, Error: ctx.Err().Error()}, true
	}
}

func TestSleepTimeoutUsesNoAttempt(t *testing.T) {
	t.Parallel()
	e := sleepEnv(t, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, 1, func(c *sleepClock, e *env) func(context.Context) (runner.Result, bool) {
		return timeoutRun(t, e, c.sleep)
	})
	shortTimeout(e)
	out := e.run(t, "t1")
	// max_attempts is 1: the task is only verified because the cut-off attempt did not count.
	if out.Status != store.TaskVerified || out.Attempts != 1 {
		t.Fatalf("outcome = %+v, want verified after 1 counted attempt\n%s", out, e.out)
	}
	wantList(t, "attempts", e.attemptStatuses(t, "t1"), "implementer:timeout", "implementer:ok", "verifier:ok")
	if evs := e.events(t, "t1", "attempt-timeout-retry"); len(evs) != 0 {
		t.Fatalf("attempt-timeout-retry events = %v, want none for a run cut off by sleep", evs)
	}
}

func TestSleepFailedRunUsesNoAttempt(t *testing.T) {
	t.Parallel()
	e := sleepEnv(t, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, 1, func(c *sleepClock, e *env) func(context.Context) (runner.Result, bool) {
		return func(context.Context) (runner.Result, bool) {
			c.sleep()
			return runner.Result{Status: runner.StatusError, Error: "connection reset"}, true
		}
	})
	out := e.run(t, "t1")
	if out.Status != store.TaskVerified || out.Attempts != 1 {
		t.Fatalf("outcome = %+v, want verified after 1 counted attempt\n%s", out, e.out)
	}
}

func TestSleepNoSleepTimeoutCountsAsAttempt(t *testing.T) {
	t.Parallel()
	e := sleepEnv(t, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, 1, func(c *sleepClock, e *env) func(context.Context) (runner.Result, bool) {
		return timeoutRun(t, e, func() {})
	})
	// The retry after the first timeout times out too, and that one counts.
	e.p.Runner.(*sleepRunner).every = true
	shortTimeout(e)
	out := e.run(t, "t1")
	if out.Status != store.TaskBlocked || out.Attempts != 1 {
		t.Fatalf("outcome = %+v, want blocked after 1 counted attempt\n%s", out, e.out)
	}
	wantList(t, "attempts", e.attemptStatuses(t, "t1"), "implementer:timeout", "implementer:timeout")
	if c := blockedClear(t, e, "t1"); c.Kind != store.ClearOperator {
		t.Fatalf("clear = %+v, want operator", c)
	}
}

func TestSleepBlockAfterSleptAttemptRecordsSleptClear(t *testing.T) {
	t.Parallel()
	e := sleepEnv(t, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("fail", "wrong")},
	}, 1, func(c *sleepClock, e *env) func(context.Context) (runner.Result, bool) {
		return func(context.Context) (runner.Result, bool) {
			c.sleep()
			return runner.Result{}, false // the fake answers; the machine slept meanwhile
		}
	})
	out := e.run(t, "t1")
	if out.Status != store.TaskBlocked {
		t.Fatalf("outcome = %+v, want blocked\n%s", out, e.out)
	}
	if c := blockedClear(t, e, "t1"); c.Kind != store.ClearSlept || !c.Free {
		t.Fatalf("clear = %+v, want slept and free", *c)
	}
}
