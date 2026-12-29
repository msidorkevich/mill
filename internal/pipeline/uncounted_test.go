package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// uncountedEvents returns the attempt numbers of the task's attempt-uncounted events and their reasons.
func uncountedEvents(t *testing.T, e *env, id string) (attempts []int, reasons []string) {
	t.Helper()
	evs, err := e.p.Store.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Kind != "attempt-uncounted" {
			continue
		}
		var d struct {
			Attempt int    `json:"attempt"`
			Reason  string `json:"reason"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		attempts = append(attempts, d.Attempt)
		reasons = append(reasons, d.Reason)
	}
	return attempts, reasons
}

func TestConvergingVerifierFailuresDoNotUseUpAttempts(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{
		runner.RoleImplementer: {
			impl(map[string]string{"hello.txt": "one\n"}), impl(map[string]string{"hello.txt": "two\n"}),
			impl(map[string]string{"hello.txt": "three\n"}), impl(map[string]string{"hello.txt": "four\n"}),
		},
		runner.RoleVerifier: {
			verdict("fail", "alpha widget missing"), verdict("fail", "bravo gadget broken"),
			verdict("fail", "charlie sprocket leaks"), verdict("pass"),
		},
	}, func(c *config.Config) { c.MaxAttempts = 2 })
	e.task(t, "t1")
	out := e.run(t, "t1")
	if out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v, want verified\n%s", out, e.out)
	}
	attempts, reasons := uncountedEvents(t, e, "t1")
	if len(attempts) != 2 || attempts[0] != 2 || attempts[1] != 3 {
		t.Fatalf("attempt-uncounted events for attempts %v, want [2 3]\n%s", attempts, e.out)
	}
	if want := "all 1 verifier finding(s) are new; none repeats a finding of attempts 1-1"; reasons[0] != want {
		t.Errorf("reason = %q, want %q", reasons[0], want)
	}
	if !strings.Contains(e.out.String(), "t1 a2 verdict   not counted toward max_attempts: all 1 verifier finding(s) are new") {
		t.Errorf("no not-counted line in the log:\n%s", e.out)
	}
	ps := prompts(e.fake, runner.RoleImplementer)
	if len(ps) != 4 {
		t.Fatalf("implementer calls = %d, want 4", len(ps))
	}
	if !strings.Contains(ps[0], "1 of 2") {
		t.Errorf("first prompt does not say attempt 1 of 2:\n%s", ps[0])
	}
	for i, p := range ps[1:] {
		if !strings.Contains(p, "2 of 2") {
			t.Errorf("prompt %d does not say attempt 2 of 2:\n%s", i+2, p)
		}
	}
}

func TestRepeatedFindingBlocksAtMaxAttempts(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{
		runner.RoleImplementer: {
			impl(map[string]string{"hello.txt": "one\n"}), impl(map[string]string{"hello.txt": "two\n"}),
			impl(map[string]string{"hello.txt": "three\n"}),
		},
		runner.RoleVerifier: {
			verdict("fail", "alpha widget missing"), verdict("fail", "alpha widget missing"), verdict("pass"),
		},
	}, func(c *config.Config) { c.MaxAttempts = 2 })
	e.task(t, "t1")
	out := e.run(t, "t1")
	if out.Status != store.TaskBlocked || !strings.Contains(out.Reason, "not verified after 2 attempt(s)") {
		t.Fatalf("outcome = %+v, want blocked after 2 attempts\n%s", out, e.out)
	}
	if attempts, _ := uncountedEvents(t, e, "t1"); len(attempts) != 0 {
		t.Errorf("attempt-uncounted events for attempts %v, want none", attempts)
	}
	if n := len(prompts(e.fake, runner.RoleImplementer)); n != 2 {
		t.Errorf("implementer calls = %d, want 2", n)
	}
	if !strings.Contains(e.out.String(), "t1 a2 verdict   counted toward max_attempts: repeats an earlier finding") {
		t.Errorf("the log does not say which finding repeated:\n%s", e.out)
	}
}

func TestBudgetStillStopsUncountedAttempts(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{
		runner.RoleImplementer: {
			impl(map[string]string{"hello.txt": "one\n"}, budget.Usage{CostUSD: 0.4}),
			impl(map[string]string{"hello.txt": "two\n"}, budget.Usage{CostUSD: 0.4}),
			impl(map[string]string{"hello.txt": "three\n"}, budget.Usage{CostUSD: 0.4}),
		},
		runner.RoleVerifier: {
			verdict("fail", "alpha widget missing"), verdict("fail", "bravo gadget broken"), verdict("pass"),
		},
	}, func(c *config.Config) {
		c.MaxAttempts = 2
		c.Budget.Attempt = budget.Limits{USD: 0.5}
		c.Budget.Size = nil
		c.Budget.Task = budget.Limits{USD: 1.0}
	})
	e.task(t, "t1")
	out := e.run(t, "t1")
	if out.Status != store.TaskBlocked || !strings.Contains(out.Reason, "task budget cannot cover another attempt") {
		t.Fatalf("outcome = %+v, want blocked by the task budget\n%s", out, e.out)
	}
	if attempts, _ := uncountedEvents(t, e, "t1"); len(attempts) != 1 || attempts[0] != 2 {
		t.Errorf("attempt-uncounted events for attempts %v, want [2]", attempts)
	}
	if n := len(prompts(e.fake, runner.RoleImplementer)); n != 2 {
		t.Errorf("implementer calls = %d, want 2", n)
	}
}

func TestUncountedAttemptsStopAtMaxAttemptsPerRun(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{
		runner.RoleImplementer: {
			impl(map[string]string{"hello.txt": "one\n"}), impl(map[string]string{"hello.txt": "two\n"}),
			impl(map[string]string{"hello.txt": "three\n"}), impl(map[string]string{"hello.txt": "four\n"}),
			impl(map[string]string{"hello.txt": "five\n"}),
		},
		runner.RoleVerifier: {
			verdict("fail", "alpha widget missing"), verdict("fail", "bravo gadget broken"),
			verdict("fail", "charlie sprocket leaks"), verdict("fail", "delta gear jammed"),
			verdict("pass"),
		},
	}, func(c *config.Config) { c.MaxAttempts = 2 })
	e.task(t, "t1")
	out := e.run(t, "t1")
	if out.Status != store.TaskBlocked || !strings.Contains(out.Reason, "not verified after 2 attempt(s)") {
		t.Fatalf("outcome = %+v, want blocked after 2 attempts\n%s", out, e.out)
	}
	if attempts, _ := uncountedEvents(t, e, "t1"); len(attempts) != 2 || attempts[0] != 2 || attempts[1] != 3 {
		t.Errorf("attempt-uncounted events for attempts %v, want [2 3]\n%s", attempts, e.out)
	}
	if n := len(prompts(e.fake, runner.RoleImplementer)); n != 4 {
		t.Errorf("implementer calls = %d, want 4", n)
	}
	if strings.Contains(e.out.String(), "t1 a4 verdict   not counted") {
		t.Errorf("attempt 4 went uncounted past the cap:\n%s", e.out)
	}
}

func TestGateFailuresStillCountTowardMaxAttempts(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -qx three hello.txt", runner.Script{
		runner.RoleImplementer: {
			impl(map[string]string{"hello.txt": "one\n"}), impl(map[string]string{"hello.txt": "two\n"}),
			impl(map[string]string{"hello.txt": "three\n"}),
		},
		runner.RoleVerifier: {verdict("pass")},
	}, func(c *config.Config) { c.MaxAttempts = 2 })
	e.task(t, "t1")
	out := e.run(t, "t1")
	if out.Status != store.TaskBlocked || out.Attempts != 2 {
		t.Fatalf("outcome = %+v, want blocked after 2 attempts\n%s", out, e.out)
	}
	if attempts, _ := uncountedEvents(t, e, "t1"); len(attempts) != 0 {
		t.Errorf("attempt-uncounted events for attempts %v, want none", attempts)
	}
	if n := len(prompts(e.fake, runner.RoleImplementer)); n != 2 {
		t.Errorf("implementer calls = %d, want 2", n)
	}
	if strings.Contains(e.out.String(), "not counted toward max_attempts") {
		t.Errorf("a gate failure went uncounted:\n%s", e.out)
	}
}
