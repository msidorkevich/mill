package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

const ndeReason = "Decide whether the task may change other.go; it is outside owns."

// ndeStep is an implementer step that writes files and reports that it needs a decision.
func ndeStep(files map[string]string) runner.Step {
	return runner.Step{Output: json.RawMessage(`{"summary":"Decide whether the task may change other.go;\n it is outside owns.","files_changed":[],"notes":"","needs_decision":true}`), Files: files}
}

// ndeBlocked checks that the task is blocked for the operator with the summary as the reason,
// after calls implementer runs.
func ndeBlocked(t *testing.T, e *env, out Outcome, calls int) {
	t.Helper()
	if out.Status != store.TaskBlocked || out.Reason != ndeReason || out.Attempts != calls {
		t.Fatalf("outcome = %+v, want blocked with %q after %d attempt(s)\n%s", out, ndeReason, calls, e.out)
	}
	if got := len(prompts(e.fake, runner.RoleImplementer)); got != calls {
		t.Fatalf("implementer runs = %d, want %d\n%s", got, calls, e.out)
	}
	tk, err := e.p.Store.GetTask(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Phase != store.PhaseImplement || tk.Reason != ndeReason {
		t.Fatalf("task phase %q reason %q, want %q and %q", tk.Phase, tk.Reason, store.PhaseImplement, ndeReason)
	}
	if c := blockedClear(t, e, "t1"); c.Kind != store.ClearOperator || c.Free {
		t.Fatalf("clear = %+v, want operator", c)
	}
}

func TestNeedsDecisionWithoutChangesBlocksAfterOneAttempt(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{
		runner.RoleImplementer: {ndeStep(nil), ndeStep(nil)},
	}, nil)
	e.task(t, "t1")
	ndeBlocked(t, e, e.run(t, "t1"), 1)
	findings, err := EarlierFindings(context.Background(), e.p.Store, "t1")
	if err != nil || len(findings) != 0 {
		t.Fatalf("findings = %+v, %v; want none", findings, err)
	}
}

func TestNeedsDecisionBlocksLaterAttemptAfterCommittedChanges(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q hello hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "bye\n"}), ndeStep(nil), ndeStep(nil)},
	}, nil)
	e.task(t, "t1")
	ndeBlocked(t, e, e.run(t, "t1"), 2)
}

func TestNeedsDecisionAfterSleepBlocksForOperator(t *testing.T) {
	t.Parallel()
	e := sleepEnv(t, runner.Script{
		runner.RoleImplementer: {ndeStep(nil), ndeStep(nil)},
	}, 3, func(c *sleepClock, e *env) func(context.Context) (runner.Result, bool) {
		return func(context.Context) (runner.Result, bool) {
			c.sleep()
			return runner.Result{}, false // the fake answers; the machine slept meanwhile
		}
	})
	ndeBlocked(t, e, e.run(t, "t1"), 1)
}

func TestNeedsDecisionWithChangesGoesOnToGate(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q hello hello.txt", runner.Script{
		runner.RoleImplementer: {ndeStep(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, nil)
	e.task(t, "t1")
	if out := e.run(t, "t1"); out.Status != store.TaskVerified || out.Attempts != 1 {
		t.Fatalf("outcome = %+v, want verified after one attempt\n%s", out, e.out)
	}
}

func TestNeedsDecisionUnsetWithoutChangesIsRetried(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{
		runner.RoleImplementer: {impl(nil), impl(map[string]string{"a": "1"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, nil)
	e.task(t, "t1")
	if out := e.run(t, "t1"); out.Status != store.TaskVerified || out.Attempts != 2 {
		t.Fatalf("outcome = %+v, want verified after two attempts\n%s", out, e.out)
	}
	want := "no changes were made: the worktree is identical to its starting point"
	if ps := prompts(e.fake, runner.RoleImplementer); !strings.Contains(ps[1], want) {
		t.Fatalf("second prompt lacks %q:\n%s", want, ps[1])
	}
}
