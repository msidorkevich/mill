package scheduler

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// prhRunner is a fake runner with its own name that records every agent start as
// "<runner> <task> <role>".
type prhRunner struct {
	*runner.Fake
	name string
	log  *prhLog
}

func (r prhRunner) Name() string { return r.name }

func (r prhRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	r.log.add(r.name + " " + req.TaskID + " " + string(req.Role))
	return r.Fake.Run(ctx, req)
}

type prhLog struct {
	mu     sync.Mutex
	events []string
}

func (l *prhLog) add(ev string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, ev)
}

func (l *prhLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

// prhIndex is the position of ev in events, -1 when absent.
func prhIndex(events []string, ev string) int { return slices.Index(events, ev) }

// prhClock is a fake wall clock. A sleep of at most limitSlice is a slice of the limit wait:
// it advances the clock by jump (a machine asleep) without waiting. Longer sleeps are the
// scheduler's polls and return after a millisecond.
type prhClock struct {
	mu         sync.Mutex
	now        time.Time
	limitSlice time.Duration
	jump       time.Duration
	slices     int
}

func (c *prhClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *prhClock) Sleep(ctx context.Context, d time.Duration) error {
	if d > c.limitSlice {
		return pollSleep(ctx, d)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.slices++
	c.now = c.now.Add(c.jump)
	return nil
}

// prhSetup builds a goal of tasks a and b, which share their owns so that b starts only once a
// ended, run by a pipeline whose implementer runs
// on a fake named "claude" and whose verifier runs on a fake named "codex", and a scheduler
// that runs one task at a time with the pipeline's NextRunner. scripts gives each runner's
// steps per task id.
func prhSetup(t *testing.T, scripts func(a, b string) (impl, ver map[string][]runner.Step)) (s *store.Store, goal, a, b string, sch *Scheduler, clock *prhClock, log *prhLog, out *syncBuf) {
	t.Helper()
	s, goal = newGoal(t, task{id: "a", owns: []string{"*.go"}}, task{id: "b", owns: []string{"*.go"}})
	a, b = store.TaskID(goal, "a"), store.TaskID(goal, "b")
	impl, ver := scripts(a, b)
	out = &syncBuf{}
	p := newPipeline(t, s, runner.FakeScript{}, out)
	clock = &prhClock{now: time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local), limitSlice: 5 * time.Millisecond, jump: 20 * time.Minute}
	p.Now = clock.Now
	log = &prhLog{}
	implTasks, verTasks := map[string]runner.Script{}, map[string]runner.Script{}
	for id, steps := range impl {
		implTasks[id] = runner.Script{runner.RoleImplementer: steps}
	}
	for id, steps := range ver {
		verTasks[id] = runner.Script{runner.RoleVerifier: steps}
	}
	p.Runner = &runner.ByRole{
		Default: prhRunner{Fake: runner.NewFake(runner.FakeScript{Tasks: implTasks}), name: "claude", log: log},
		Roles: map[runner.Role]runner.Runner{
			runner.RoleVerifier: prhRunner{Fake: runner.NewFake(runner.FakeScript{Tasks: verTasks}), name: "codex", log: log},
		},
	}
	sch = &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 1, RunTask: p.Run, Gates: pipelineGates(p), NextRunner: p.NextRunner, Out: out,
		Now: clock.Now, Sleep: clock.Sleep, LimitPollInterval: clock.limitSlice}
	return s, goal, a, b, sch, clock, log, out
}

func TestRateLimitOnVerifierRunnerLetsImplementersOnOtherRunnerStart(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local)
	s, goal, a, b, sch, _, log, out := prhSetup(t, func(a, b string) (map[string][]runner.Step, map[string][]runner.Step) {
		return map[string][]runner.Step{a: {authPauseImpl("a.go")}, b: {authPauseImpl("b.go")}},
			map[string][]runner.Step{
				a: {{RateLimit: &runner.RateLimit{Type: "five_hour", ResetsAt: start.Add(time.Hour)}}},
				b: {authPausePass()},
			}
	})
	res, err := sch.RunGoal(context.Background(), goal, Options{})
	if err != nil {
		t.Fatalf("RunGoal error = %v\n%s", err, out)
	}
	if res.Status != store.GoalBlocked || !strings.Contains(res.Reason, "rate limited: "+a) {
		t.Fatalf("goal = %+v, want blocked by a's rate limit\n%s", res, out)
	}
	if got := status(t, s, a); got.Status != store.TaskBlocked {
		t.Errorf("a = %+v, want blocked", got)
	}
	if got := status(t, s, b); got.Status != store.TaskVerified {
		t.Errorf("b = %+v, want verified: its implementer runs on claude, not on the limited codex\n%s", got, out)
	}
	evs := log.snapshot()
	limited, implB := prhIndex(evs, "codex "+a+" verifier"), prhIndex(evs, "claude "+b+" implementer")
	if limited < 0 || implB < limited {
		t.Fatalf("events = %v, want b's implementer to start after a's verifier hit the limit", evs)
	}
}

func TestAuthFailureOnVerifierRunnerLetsImplementersOnOtherRunnerStart(t *testing.T) {
	t.Parallel()
	s, goal, a, b, sch, _, log, out := prhSetup(t, func(a, b string) (map[string][]runner.Step, map[string][]runner.Step) {
		return map[string][]runner.Step{a: {authPauseImpl("a.go")}, b: {authPauseImpl("b.go")}},
			map[string][]runner.Step{a: {{AuthError: "Failed to authenticate"}}, b: {authPausePass()}}
	})
	res, err := sch.RunGoal(context.Background(), goal, Options{})
	var ae *AuthError
	if !errors.As(err, &ae) || ae.Runner != "codex" {
		t.Fatalf("RunGoal = %+v, %v; want an AuthError for codex\n%s", res, err, out)
	}
	evs := log.snapshot()
	authA, implB := prhIndex(evs, "codex "+a+" verifier"), prhIndex(evs, "claude "+b+" implementer")
	if authA < 0 || implB < authA {
		t.Fatalf("events = %v, want b's implementer to start after a's verifier login failed", evs)
	}
	if i := prhIndex(evs, "codex "+b+" verifier"); i >= 0 {
		t.Fatalf("events = %v: b's verifier started on the logged-out codex", evs)
	}
	for _, id := range []string{a, b} {
		got := status(t, s, id)
		if got.Status != store.TaskPending || got.Reason != pipeline.AuthReason("codex") {
			t.Errorf("%s = %+v, want pending with %q", id, got, pipeline.AuthReason("codex"))
		}
	}
	g, err := s.GetGoal(context.Background(), goal)
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != store.GoalBlocked || g.Reason != pipeline.AuthReason("codex") {
		t.Errorf("goal = %s %q, want blocked naming codex", g.Status, g.Reason)
	}
}

func TestWaitOnLimitResumesAfterLimitedRunnerReset(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local)
	reset := start.Add(time.Hour - LimitResetSlack)
	s, goal, a, b, sch, clock, log, out := prhSetup(t, func(a, b string) (map[string][]runner.Step, map[string][]runner.Step) {
		return map[string][]runner.Step{a: {authPauseImpl("a.go")}, b: {authPauseImpl("b.go")}},
			map[string][]runner.Step{
				a: {{RateLimit: &runner.RateLimit{Type: "five_hour", ResetsAt: reset}}, authPausePass()},
				b: {authPausePass()},
			}
	})
	res, err := sch.RunGoal(context.Background(), goal, Options{WaitOnLimit: true})
	if err != nil || res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", res, err, out)
	}
	if !strings.Contains(out.String(), "waiting until 11:00 to resume the tasks on codex") {
		t.Fatalf("output does not show the wait for codex's reset:\n%s", out)
	}
	if clock.slices == 0 || clock.Now().Before(reset.Add(LimitResetSlack)) {
		t.Fatalf("the wait ended at %s after %d slice(s), before codex's reset %s", clock.Now(), clock.slices, reset)
	}
	for _, id := range []string{a, b} {
		if got := status(t, s, id); got.Status != store.TaskVerified {
			t.Errorf("%s = %+v, want verified", id, got)
		}
	}
	evs := log.snapshot()
	if n := strings.Count(strings.Join(evs, "\n"), "codex "+a+" verifier"); n != 2 {
		t.Errorf("events = %v, want a's verifier twice (limited, then resumed)", evs)
	}
}
