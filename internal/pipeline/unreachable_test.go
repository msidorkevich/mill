package pipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// unreachable is a fake step whose run could not reach the API.
func unreachable() runner.Step {
	return runner.Step{Error: "API Error: Can't reach the API server (ENOTFOUND)", Unreachable: true}
}

func TestUnreachableImplementerBlocksWithUnreachableReason(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q hello hello.txt", runner.Script{
		runner.RoleImplementer: {unreachable()},
	}, nil)
	e.task(t, "t1")
	out := e.run(t, "t1")
	if out.Status != store.TaskBlocked || !out.Unreachable || out.RateLimited || !strings.HasPrefix(out.Reason, "unreachable:") {
		t.Fatalf("outcome = %+v, want blocked, unreachable\n%s", out, e.out)
	}
	if !strings.HasSuffix(out.Reason, "mill resumes once the API and origin can be reached") || !strings.Contains(out.Reason, "ENOTFOUND") {
		t.Fatalf("reason = %q", out.Reason)
	}
	if out.Attempts != 0 {
		t.Fatalf("attempts = %d, want 0: an unreachable run is no attempt", out.Attempts)
	}
	tk, err := e.p.Store.GetTask(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked || !strings.HasPrefix(tk.Reason, "unreachable:") {
		t.Fatalf("task = %s %q, want blocked unreachable", tk.Status, tk.Reason)
	}
	wantList(t, "attempts", e.attemptStatuses(t, "t1"), "implementer:unreachable")
}

func TestUnreachableRunsDoNotUseUpMaxAttempts(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q hello hello.txt", runner.Script{
		runner.RoleImplementer: {unreachable(), unreachable(), impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, func(c *config.Config) { c.MaxAttempts = 1 })
	e.task(t, "t1")
	for i := 0; i < 2; i++ {
		if out := e.run(t, "t1"); out.Status != store.TaskBlocked || !out.Unreachable {
			t.Fatalf("run %d outcome = %+v, want blocked, unreachable\n%s", i+1, out, e.out)
		}
	}
	if out := e.run(t, "t1"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v, want verified\n%s", out, e.out)
	}
	wantList(t, "attempts", e.attemptStatuses(t, "t1"),
		"implementer:unreachable", "implementer:unreachable", "implementer:ok", "verifier:ok")
}

func TestUnreachableRunsDoNotEscalateTheModel(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q hello hello.txt", runner.Script{
		runner.RoleImplementer: {unreachable(), unreachable(), impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, func(c *config.Config) { c.MaxAttempts = 1 })
	e.modelTask(t, "esc", "S", "low", "")
	for i := 0; i < 2; i++ {
		if out := e.run(t, "esc"); !out.Unreachable {
			t.Fatalf("run %d outcome = %+v, want unreachable\n%s", i+1, out, e.out)
		}
	}
	if out := e.run(t, "esc"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v, want verified\n%s", out, e.out)
	}
	wantList(t, "attempt models", e.attemptModels(t, "esc"),
		"implementer 1 haiku (mapping S/low)", "implementer 2 haiku (mapping S/low)",
		"implementer 3 haiku (mapping S/low)", "verifier 3 sonnet (verifier floor sonnet)")
}

func TestUnreachableVerifierSetsOutcomeAndAttemptStatus(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q hello hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {unreachable(), verdict("pass")},
	}, nil)
	e.task(t, "t1")
	out := e.run(t, "t1")
	if out.Status != store.TaskBlocked || !out.Unreachable || !strings.HasPrefix(out.Reason, "unreachable:") {
		t.Fatalf("outcome = %+v, want blocked, unreachable\n%s", out, e.out)
	}
	wantList(t, "attempts", e.attemptStatuses(t, "t1"), "implementer:ok", "verifier:unreachable")
	// The task resumes at the verifier once the API can be reached.
	if out := e.run(t, "t1"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v, want verified\n%s", out, e.out)
	}
	if got := prompts(e.fake, runner.RoleImplementer); len(got) != 1 {
		t.Fatalf("implementer runs = %d, want 1", len(got))
	}
	wantList(t, "attempts", e.attemptStatuses(t, "t1"), "implementer:ok", "verifier:unreachable", "verifier:ok")
}

func TestUnreachableRunKeepsEarlierFindingsForNextAttempt(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "helo\n"}), unreachable(), impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("fail", "typo: helo"), verdict("pass")},
	}, func(c *config.Config) { c.MaxAttempts = 2 })
	e.modelTask(t, "t1", "S", "low", "")
	if out := e.run(t, "t1"); out.Status != store.TaskBlocked || !out.Unreachable {
		t.Fatalf("outcome = %+v, want blocked, unreachable\n%s", out, e.out)
	}
	if out := e.run(t, "t1"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v, want verified\n%s", out, e.out)
	}
	ps := prompts(e.fake, runner.RoleImplementer)
	if len(ps) != 3 {
		t.Fatalf("implementer runs = %d, want 3", len(ps))
	}
	for i, p := range ps[1:] {
		if !strings.Contains(p, "typo: helo") {
			t.Fatalf("implementer prompt %d lacks the findings from before the unreachable run:\n%s", i+2, p)
		}
	}
	// Only attempt 1 failed with findings: attempts 2 and 3 run one tier up from it.
	wantList(t, "attempt models", e.attemptModels(t, "t1"),
		"implementer 1 haiku (mapping S/low)", "verifier 1 sonnet (verifier floor sonnet)",
		"implementer 2 sonnet (escalated after attempt 1 failed)",
		"implementer 3 sonnet (escalated after attempt 1 failed)", "verifier 3 sonnet (implementer tier)")
}
