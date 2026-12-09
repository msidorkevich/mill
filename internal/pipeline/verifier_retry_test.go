package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

const vrtServerErr = "API Error: 500"

// vrtSetup creates task id in a temp repo whose gate checks hello.txt, with the fake runner
// playing script and a fixed clock.
func vrtSetup(t *testing.T, id string, script runner.Script) *env {
	t.Helper()
	e := setup(t, "test -f hello.txt", script, nil)
	clock := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	e.p.Now = func() time.Time { return clock }
	e.task(t, id)
	return e
}

// vrtRoles lists the roles of the fake runner's calls from the from-th on, in order.
func vrtRoles(e *env, from int) string {
	var roles []string
	for _, c := range e.fake.Calls()[from:] {
		roles = append(roles, string(c.Role))
	}
	return strings.Join(roles, " ")
}

// vrtStoredRoles lists the roles of the task's attempt rows, in order.
func vrtStoredRoles(t *testing.T, e *env, id string) string {
	t.Helper()
	as, err := e.p.Store.Attempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var roles []string
	for _, a := range as {
		roles = append(roles, a.Role)
	}
	return strings.Join(roles, " ")
}

func vrtErrorStep() runner.Step {
	return runner.Step{Error: vrtServerErr}
}

func TestVerifierErrorRerunsVerifierAlone(t *testing.T) {
	t.Parallel()
	e := vrtSetup(t, "v500", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {vrtErrorStep(), verdict("pass")},
	})
	out := e.run(t, "v500")
	if out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if got := vrtRoles(e, 0); got != "implementer verifier verifier" {
		t.Fatalf("runner calls = %s, want implementer verifier verifier", got)
	}
	if got := vrtStoredRoles(t, e, "v500"); got != "implementer verifier verifier" {
		t.Fatalf("attempt rows = %s, want implementer verifier verifier", got)
	}
	if got := e.attemptStatuses(t, "v500"); got[1] != "verifier:error" {
		t.Fatalf("attempts = %v, want the first verifier recorded as an error", got)
	}
	if evs := e.events(t, "v500", "attempt-findings"); len(evs) != 0 {
		t.Fatalf("findings were recorded for the verifier's error: %v", evs)
	}
}

func TestUnparsableVerifierAnswerRerunsVerifierAlone(t *testing.T) {
	t.Parallel()
	e := vrtSetup(t, "vbad", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {{Output: json.RawMessage(`{"summary":"no verdict field"}`)}, verdict("pass")},
	})
	out := e.run(t, "vbad")
	if out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if got := vrtRoles(e, 0); got != "implementer verifier verifier" {
		t.Fatalf("runner calls = %s, want implementer verifier verifier", got)
	}
	if n := len(prompts(e.fake, runner.RoleImplementer)); n != 1 {
		t.Fatalf("implementer ran %d time(s), want 1", n)
	}
	if evs := e.events(t, "vbad", "attempt-findings"); len(evs) != 0 {
		t.Fatalf("findings were recorded for the unusable answer: %v", evs)
	}
}

func TestVerifierWithoutVerdictBlocksInVerify(t *testing.T) {
	t.Parallel()
	e := vrtSetup(t, "vnone", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier: {
			vrtErrorStep(), transientStep(), vrtErrorStep(),
			verdict("pass"),
		},
	})
	out := e.run(t, "vnone")
	if out.Status != store.TaskBlocked {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	tk, err := e.p.Store.GetTask(context.Background(), "vnone")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked || tk.Phase != store.PhaseVerify {
		t.Fatalf("task = %s in phase %s, want blocked in verify", tk.Status, tk.Phase)
	}
	if !strings.Contains(out.Reason, vrtServerErr) || !strings.Contains(out.Reason, "mill run --retry-blocked") {
		t.Fatalf("reason = %q, want the last error and `mill run --retry-blocked`", out.Reason)
	}
	if got := vrtRoles(e, 0); got != "implementer verifier verifier verifier" {
		t.Fatalf("runner calls = %s, want the implementer once and the verifier 3 times", got)
	}
	if evs := e.events(t, "vnone", "attempt-findings"); len(evs) != 0 {
		t.Fatalf("findings were recorded without a verdict: %v", evs)
	}

	before := len(e.fake.Calls())
	out = e.run(t, "vnone")
	if out.Status != store.TaskVerified {
		t.Fatalf("retry = %+v\n%s", out, e.out)
	}
	if got := vrtRoles(e, before); got != "verifier" {
		t.Fatalf("retry runner calls = %s, want one verifier call and no implementer", got)
	}
	if !strings.Contains(e.out.String(), "resuming at the verifier") {
		t.Fatalf("output lacks the resume line:\n%s", e.out)
	}
}
