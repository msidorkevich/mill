package pipeline

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

var (
	resumeRoleImplUsage   = budget.Usage{InputTokens: 100, OutputTokens: 10, CacheWriteTokens: 4, CacheReadTokens: 6, CostUSD: 0.04}
	resumeRoleFirstUsage  = budget.Usage{InputTokens: 200, OutputTokens: 20, CacheWriteTokens: 5, CacheReadTokens: 7, CostUSD: 0.02}
	resumeRoleSecondUsage = budget.Usage{InputTokens: 300, OutputTokens: 30, CacheWriteTokens: 8, CacheReadTokens: 9, CostUSD: 0.01}
)

// resumeRoleSetup is task "r" whose implementer succeeds, whose gate passes, whose first
// verifier run ends as first says and whose second passes.
func resumeRoleSetup(t *testing.T, first runner.Step) *env {
	t.Helper()
	first.Usage = []budget.Usage{resumeRoleFirstUsage}
	second := verdict("pass")
	second.Usage = []budget.Usage{resumeRoleSecondUsage}
	e := setup(t, "test -f hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"}, resumeRoleImplUsage)},
		runner.RoleVerifier:    {first, second},
	}, nil)
	clock := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	e.p.Now = func() time.Time { return clock }
	e.p.LiveUsageInterval = time.Millisecond
	e.p.GateSlotPoll = time.Millisecond
	e.task(t, "r")
	return e
}

// resumeRoleCheck runs task "r" again and checks that it resumed at the verifier, ended
// verified with one verifier row, and counts the usage of every run.
func resumeRoleCheck(t *testing.T, e *env) {
	t.Helper()
	ctx := context.Background()
	callsBefore := len(e.fake.Calls())
	out := e.run(t, "r")
	if out.Status != store.TaskVerified {
		t.Fatalf("second run = %+v\n%s", out, e.out)
	}
	if !strings.Contains(e.out.String(), "resuming at the verifier") {
		t.Fatalf("output lacks the resume line:\n%s", e.out)
	}
	if calls := e.fake.Calls()[callsBefore:]; len(calls) != 1 || calls[0].Role != runner.RoleVerifier {
		t.Fatalf("second run calls = %+v, want exactly one verifier call", calls)
	}
	if tk, err := e.p.Store.GetTask(ctx, "r"); err != nil || tk.Status != store.TaskVerified {
		t.Fatalf("task = %+v, %v; want verified", tk, err)
	}

	attempts, err := e.p.Store.Attempts(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	var verifiers []store.Attempt
	for _, a := range attempts {
		if a.Role == string(runner.RoleVerifier) {
			verifiers = append(verifiers, a)
		}
	}
	if len(verifiers) != 1 || verifiers[0].N != 1 || verifiers[0].Status != string(runner.StatusOK) {
		t.Fatalf("verifier rows = %+v, want one for attempt 1 with status ok", verifiers)
	}
	resumeRoleWantUsage(t, "verifier row", verifiers[0].Usage, resumeRoleFirstUsage.Add(resumeRoleSecondUsage))

	total := resumeRoleImplUsage.Add(resumeRoleFirstUsage).Add(resumeRoleSecondUsage)
	spent, err := e.p.Store.TaskUsage(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	resumeRoleWantUsage(t, "task spend", spent, total)
	resumeRoleWantUsage(t, "outcome usage", out.Usage, total)
}

// resumeRoleWantUsage compares usage, allowing for float rounding in the cost.
func resumeRoleWantUsage(t *testing.T, what string, got, want budget.Usage) {
	t.Helper()
	costDiff := math.Abs(got.CostUSD - want.CostUSD)
	got.CostUSD, want.CostUSD = 0, 0
	if got != want || costDiff > 1e-9 {
		t.Fatalf("%s = %+v (cost off by %g), want %+v", what, got, costDiff, want)
	}
}

func TestResumeAfterVerifierRateLimitReusesTheAttemptRow(t *testing.T) {
	t.Parallel()
	e := resumeRoleSetup(t, runner.Step{RateLimit: &runner.RateLimit{Type: "five_hour"}})
	out := e.run(t, "r")
	if out.Status != store.TaskBlocked || !out.RateLimited {
		t.Fatalf("first run = %+v, want blocked by the rate limit\n%s", out, e.out)
	}
	resumeRoleCheck(t, e)
}

func TestResumeAfterVerifierAuthErrorReusesTheAttemptRow(t *testing.T) {
	t.Parallel()
	e := resumeRoleSetup(t, runner.Step{AuthError: "authentication_error"})
	out := e.run(t, "r")
	if out.Status != store.TaskPending || !out.AuthExpired {
		t.Fatalf("first run = %+v, want pending on the expired login\n%s", out, e.out)
	}
	resumeRoleCheck(t, e)
}

func TestResumeNeverRestartsAFinishedAttemptRow(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"ok", "fail"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e := resumeRoleSetup(t, runner.Step{})
			role := string(runner.RoleVerifier)
			id, err := e.p.Store.StartAttempt(ctx, "r", 1, role)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.p.Store.FinishAttempt(ctx, id, status, resumeRoleFirstUsage, false, "", ""); err != nil {
				t.Fatal(err)
			}
			_, err = e.p.Store.StartAttempt(ctx, "r", 1, role)
			if err == nil {
				t.Fatalf("StartAttempt on a %s row succeeded", status)
			}
			for _, want := range []string{"attempt r #1 verifier", "finished with status " + status} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
		})
	}
}
