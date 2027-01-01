package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// rbrRunner commits file holding body on the base branch in root once the first implementer has
// returned: the attempt has started and has not reached its gate.
type rbrRunner struct {
	runner.Runner
	root, file, body string
	tip              string // the base tip after the commit
}

func (r *rbrRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	res, err := r.Runner.Run(ctx, req)
	if err != nil || req.Role != runner.RoleImplementer || r.tip != "" {
		return res, err
	}
	if err := os.WriteFile(filepath.Join(r.root, r.file), []byte(r.body), 0o644); err != nil {
		return res, err
	}
	r.tip, err = gitx.CommitAll(ctx, r.root, "base changes "+r.file)
	return res, err
}

// rbrSetup is an env with task "t", whose base gets a commit of file holding body while its
// first implementer runs.
func rbrSetup(t *testing.T, check, file, body string, maxAttempts int, script runner.Script) (*env, *rbrRunner) {
	t.Helper()
	e := setup(t, check, script, func(c *config.Config) { c.MaxAttempts = maxAttempts })
	e.task(t, "t")
	r := &rbrRunner{Runner: e.fake, root: e.root, file: file, body: body}
	e.p.Runner = r
	return e, r
}

// rbrResolved is a resolver run that keeps both changes of README, rbrUnresolved one that
// settles nothing.
func rbrResolved() runner.Step {
	return runner.Step{Output: json.RawMessage(`{"summary":"kept both lines","resolved":["README"]}`),
		Files: map[string]string{"README": "from base\nfrom task\n"}}
}

func rbrUnresolved() runner.Step {
	return runner.Step{Output: json.RawMessage(`{"summary":"could not decide","resolved":[]}`)}
}

// rbrAttempts lists the attempt rows of task "t" as "<role> <n>", in the order they started.
func rbrAttempts(t *testing.T, e *env) []string {
	t.Helper()
	as, err := e.p.Store.Attempts(context.Background(), "t")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, a := range as {
		out = append(out, fmt.Sprintf("%s %d", a.Role, a.N))
	}
	return out
}

// rbrGatedOn requires the last gate of task "t" to have run at its current head, which holds tip.
func rbrGatedOn(t *testing.T, e *env, tip string) {
	t.Helper()
	gates := e.events(t, "t", "task-gate")
	if len(gates) == 0 {
		t.Fatalf("no gate ran\n%s", e.out)
	}
	br := prepFollowBranch(t, e, "t")
	if head := gates[len(gates)-1]["head"]; head != br.HeadSHA || !prepFollowHas(t, e, tip, br.HeadSHA) {
		t.Fatalf("gate ran at %v, want the head %s holding the base tip %s", head, br.HeadSHA, tip)
	}
	if br.StartSHA != tip {
		t.Fatalf("starting point = %s, want the base tip %s", br.StartSHA, tip)
	}
}

func TestAttemptRebasesOntoBaseMovedDuringImplementer(t *testing.T) {
	t.Parallel()
	e, r := rbrSetup(t, `test -f base.txt && test -f t.txt`, "base.txt", "base only\n", 1, runner.Script{
		runner.RoleImplementer: {goalImpl("t.txt", "t\n")},
		runner.RoleVerifier:    {verdict("pass")},
	})
	if out := e.run(t, "t"); out.Status != store.TaskVerified || out.Attempts != 1 {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	rbrGatedOn(t, e, r.tip)
	if evs := rbgEvents(t, e, "t"); len(evs) != 1 || evs[0].NewStart != r.tip || evs[0].Onto != "main" {
		t.Fatalf("task-rebased events = %+v, want one onto main at %s", evs, r.tip)
	}
	wantList(t, "attempts", rbrAttempts(t, e), "implementer 1", "verifier 1")
	// The verifier reviews the task's own change from the new starting point.
	if p := prompts(e.fake, runner.RoleVerifier)[0]; strings.Contains(p, "base only") || strings.Contains(p, "Changed on the base since") {
		t.Fatalf("verifier prompt holds the base's change:\n%s", p)
	}
}

func TestAttemptRebaseOfRetriedTaskGatesOnCurrentBaseTip(t *testing.T) {
	t.Parallel()
	e := setup(t, `test -f base.txt`, runner.Script{
		runner.RoleImplementer: {goalImpl("t.txt", "t\n"), goalImpl("t.txt", "t2\n")},
		runner.RoleVerifier:    {verdict("pass")},
	}, func(c *config.Config) { c.MaxAttempts = 1 })
	e.task(t, "t")
	if out := e.run(t, "t"); out.Status != store.TaskBlocked {
		t.Fatalf("first run = %+v\n%s", out, e.out)
	}
	tip := rbgBaseCommit(t, e, "base.txt", "base\n")
	if out := e.run(t, "t"); out.Status != store.TaskVerified {
		t.Fatalf("retry = %+v\n%s", out, e.out)
	}
	rbrGatedOn(t, e, tip)
}

func TestAttemptRebaseConflictFailsAttemptWithoutGate(t *testing.T) {
	t.Parallel()
	e, r := rbrSetup(t, `true`, "README", "from base\n", 2, runner.Script{
		runner.RoleImplementer: {goalImpl("README", "from task\n"), goalImpl("t.txt", "t\n")},
		runner.RoleResolver:    {rbrUnresolved(), rbrUnresolved()},
	})
	if out := e.run(t, "t"); out.Status != store.TaskBlocked || out.Attempts != 2 {
		t.Fatalf("outcome = %+v, want blocked after 2 implementer attempts\n%s", out, e.out)
	}
	if gates := e.events(t, "t", "task-gate"); len(gates) != 0 {
		t.Fatalf("gates ran after an unresolved conflict: %v", gates)
	}
	wantList(t, "attempts", rbrAttempts(t, e), "implementer 1", "resolver 2", "implementer 3", "resolver 4")
	ps := prompts(e.fake, runner.RoleImplementer)
	for _, want := range []string{"conflicts with what is on its base main at " + r.tip[:10], "could not decide"} {
		if strings.Contains(ps[0], want) || !strings.Contains(ps[1], want) {
			t.Fatalf("the second implementer prompt, and only it, must hold %q:\n%s", want, ps[1])
		}
	}
	if !strings.Contains(e.out.String(), "t a1 rebase    FAIL: ") {
		t.Fatalf("log lacks the failed rebase:\n%s", e.out)
	}
	if evs := rbgEvents(t, e, "t"); len(evs) != 0 {
		t.Fatalf("task-rebased events = %+v, want none", evs)
	}
}

func TestAttemptRebaseResolverTakesItsOwnAttemptNumber(t *testing.T) {
	t.Parallel()
	e, r := rbrSetup(t, `true`, "README", "from base\n", 2, runner.Script{
		runner.RoleImplementer: {goalImpl("README", "from task\n"), goalImpl("t.txt", "t\n")},
		runner.RoleResolver:    {rbrResolved()},
		// The first run gives no verdict, so the verifier alone runs again.
		runner.RoleVerifier: {{Error: "boom"}, verdict("fail", "t.txt is missing"), verdict("pass")},
	})
	if out := e.run(t, "t"); out.Status != store.TaskVerified || out.Attempts != 2 {
		t.Fatalf("outcome = %+v, want verified in the second of 2 implementer attempts\n%s", out, e.out)
	}
	wantList(t, "attempts", rbrAttempts(t, e),
		"implementer 1", "resolver 2", "verifier 3", "verifier 4", "implementer 5", "verifier 5")
	rbrGatedOn(t, e, r.tip)
}

func TestAttemptRebaseInGateOnlyAttemptKeepsNumbersUnique(t *testing.T) {
	t.Parallel()
	e := rbgSetup(t, "README", "from task\n", rbrResolved())
	tip := rbgBaseCommit(t, e, "README", "from base\n")
	e.fake = runner.NewFake(runner.Script{
		runner.RoleResolver: {rbrResolved()},
		runner.RoleVerifier: {verdict("pass")},
	})
	e.p.Runner = e.fake
	// A follow whose move succeeded starts with a gate-only attempt.
	out, err := e.p.Follow(context.Background(), "t", func(context.Context, store.Task) (FollowMoved, error) {
		return FollowMoved{}, nil
	})
	if err != nil || out.Status != store.TaskVerified || out.Attempts != 0 {
		t.Fatalf("outcome = %+v, %v\n%s", out, err, e.out)
	}
	wantList(t, "attempts", rbrAttempts(t, e), "implementer 1", "verifier 1", "resolver 2", "verifier 3")
	rbrGatedOn(t, e, tip)
	gates := e.events(t, "t", "task-gate")
	if n := gates[len(gates)-1]["attempt"]; n != float64(3) {
		t.Fatalf("gate attempt = %v, want 3: the resolver took 2", n)
	}
}

func TestAttemptRebaseResolverAtUsageLimitBlocksTask(t *testing.T) {
	t.Parallel()
	reset := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	e, _ := rbrSetup(t, `true`, "README", "from base\n", 2, runner.Script{
		runner.RoleImplementer: {goalImpl("README", "from task\n")},
		runner.RoleResolver:    {{RateLimit: &runner.RateLimit{Type: "five_hour", ResetsAt: reset}}},
	})
	out := e.run(t, "t")
	if out.Status != store.TaskBlocked || !out.RateLimited || !out.ResetsAt.Equal(reset) || out.LimitRunner != e.p.runnerName(runner.RoleResolver) {
		t.Fatalf("outcome = %+v, want blocked by the usage limit until %s\n%s", out, reset, e.out)
	}
	if task := e.storedTask(t, "t"); task.Status != store.TaskBlocked || task.Reason != out.Reason {
		t.Fatalf("stored task = %s (%s), want blocked (%s)", task.Status, task.Reason, out.Reason)
	}
	if gates := e.events(t, "t", "task-gate"); len(gates) != 0 {
		t.Fatalf("gates ran after the resolver stopped: %v", gates)
	}
}

func TestAttemptRebaseLeavesUnmovedBaseAlone(t *testing.T) {
	t.Parallel()
	e := rbgSetup(t, "t.txt", "t\n")
	if evs := rbgEvents(t, e, "t"); len(evs) != 0 {
		t.Fatalf("task-rebased events = %+v, want none", evs)
	}
	wantList(t, "attempts", rbrAttempts(t, e), "implementer 1", "verifier 1")
	if n := len(e.events(t, "t", "task-gate")); n != 1 {
		t.Fatalf("gates = %d, want 1", n)
	}
}

// rbrSlot cancels the run when it waits for the slot of its verifier, the second one it asks for.
type rbrSlot struct {
	asked  int
	cancel context.CancelFunc
}

func (s *rbrSlot) Acquire(ctx context.Context) error {
	if s.asked++; s.asked == 2 {
		s.cancel()
	}
	return ctx.Err()
}

func (s *rbrSlot) Release() {}

func TestAttemptRebaseInterruptedBeforeVerifierResumesAfterResolverNumber(t *testing.T) {
	t.Parallel()
	e, _ := rbrSetup(t, `true`, "README", "from base\n", 1, runner.Script{
		runner.RoleImplementer: {goalImpl("README", "from task\n")},
		runner.RoleResolver:    {rbrResolved()},
		runner.RoleVerifier:    {verdict("pass")},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out, err := e.p.Run(WithAgentSlot(ctx, &rbrSlot{cancel: cancel}), "t")
	if err != nil || out.Status != store.TaskBlocked || out.Reason != "interrupted" {
		t.Fatalf("outcome = %+v, %v\n%s", out, err, e.out)
	}
	if out := e.run(t, "t"); out.Status != store.TaskVerified {
		t.Fatalf("resumed outcome = %+v\n%s", out, e.out)
	}
	wantList(t, "attempts", rbrAttempts(t, e), "implementer 1", "resolver 2", "verifier 3")
}
