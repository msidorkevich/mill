package pipeline

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// prhNamed is a fake runner with its own name.
type prhNamed struct {
	*runner.Fake
	name string
}

func (r prhNamed) Name() string { return r.name }

// prhRunnerSlot records the runners the pipeline paused and acquired slots for.
type prhRunnerSlot struct {
	paused   []string
	acquired []string
}

func (s *prhRunnerSlot) Acquire(context.Context) error { return nil }
func (s *prhRunnerSlot) Release()                      {}
func (s *prhRunnerSlot) PauseAgents()                  { s.paused = append(s.paused, "*") }
func (s *prhRunnerSlot) PauseRunner(name string)       { s.paused = append(s.paused, name) }
func (s *prhRunnerSlot) AcquireFor(_ context.Context, name string) error {
	s.acquired = append(s.acquired, name)
	return nil
}

// prhByRole runs the implementer on a fake named "claude" (the env's own fake) and the
// verifier on a fake named "codex" playing ver.
func prhByRole(e *env, ver []runner.Step) {
	e.p.Runner = &runner.ByRole{
		Default: prhNamed{Fake: e.fake, name: "claude"},
		Roles: map[runner.Role]runner.Runner{
			runner.RoleVerifier: prhNamed{Fake: runner.NewFake(runner.Script{runner.RoleVerifier: ver}), name: "codex"},
		},
	}
}

func TestAuthExpiredVerifierNamesVerifierRunner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t, "test -f hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
	}, nil)
	prhByRole(e, []runner.Step{{AuthError: "authentication_error"}})
	e.task(t, "t1")
	slot := &prhRunnerSlot{}
	out, err := e.p.Run(WithAgentSlot(ctx, slot), "t1")
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, e.out)
	}
	want := AuthReason("codex")
	if out.Status != store.TaskPending || !out.AuthExpired || out.AuthRunner != "codex" || out.Reason != want {
		t.Fatalf("outcome = %+v, want pending, AuthRunner codex, reason %q\n%s", out, want, e.out)
	}
	if !strings.Contains(want, "codex") {
		t.Fatalf("reason %q does not name codex", want)
	}
	if tk, err := e.p.Store.GetTask(ctx, "t1"); err != nil || tk.Status != store.TaskPending || tk.Reason != want {
		t.Fatalf("task = %+v, %v; want pending with %q", tk, err, want)
	}
	if len(slot.paused) != 1 || slot.paused[0] != "codex" {
		t.Fatalf("paused runners = %v, want only codex", slot.paused)
	}
	if len(slot.acquired) < 2 || slot.acquired[0] != "claude" || slot.acquired[len(slot.acquired)-1] != "codex" {
		t.Fatalf("acquired slots for %v, want claude for the implementer then codex for the verifier", slot.acquired)
	}
}

func TestRateLimitedVerifierReportsVerifierRunner(t *testing.T) {
	t.Parallel()
	e := setup(t, "test -f hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
	}, nil)
	reset := time.Date(2026, 12, 1, 11, 0, 0, 0, time.Local)
	prhByRole(e, []runner.Step{{RateLimit: &runner.RateLimit{Type: "five_hour", ResetsAt: reset}}})
	e.task(t, "t1")
	out := e.run(t, "t1")
	if out.Status != store.TaskBlocked || !out.RateLimited || out.LimitRunner != "codex" || !out.ResetsAt.Equal(reset) {
		t.Fatalf("outcome = %+v, want blocked, rate limited on codex\n%s", out, e.out)
	}
}

func TestNextRunnerIsVerifierRunnerWhenTaskResumesAtVerifier(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t, "test -f hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
	}, nil)
	prhByRole(e, []runner.Step{{RateLimit: &runner.RateLimit{Type: "five_hour"}}})
	e.task(t, "t1")
	if got, err := e.p.NextRunner(ctx, "t1"); err != nil || got != "claude" {
		t.Fatalf("NextRunner before the first run = %q, %v; want claude", got, err)
	}
	if out := e.run(t, "t1"); !out.RateLimited {
		t.Fatalf("outcome = %+v, want rate limited\n%s", out, e.out)
	}
	if got, err := e.p.NextRunner(ctx, "t1"); err != nil || got != "codex" {
		t.Fatalf("NextRunner after the verifier hit the limit = %q, %v; want codex (it resumes at the verifier)", got, err)
	}
}
