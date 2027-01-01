package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

const (
	ttrTimeout      = 20 * time.Millisecond
	ttrRetriedBlock = "; it was already retried once with twice the timeout"
)

// ttrRunner lets the implementer calls listed in hang (1 is the first) write partial.txt and
// wait until their run is stopped. Every other call goes to the fake with a context that never
// ends, so it finishes however late its timeout is noticed.
type ttrRunner struct {
	fake         *runner.Fake
	hang         []int
	hangVerifier bool
	onHang       func() // when set, runs before a hanging call waits
	calls        int
	prompts      []string // of every implementer call
	dirty        []string // git status of the worktree as each implementer call started
}

func (r *ttrRunner) Name() string { return r.fake.Name() }

func (r *ttrRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	hang := req.Role == runner.RoleVerifier && r.hangVerifier
	if req.Role == runner.RoleImplementer {
		r.calls++
		r.prompts = append(r.prompts, req.Prompt)
		st, err := gitx.Run(context.WithoutCancel(ctx), req.Dir, "status", "--porcelain")
		if err != nil {
			return runner.Result{}, err
		}
		r.dirty = append(r.dirty, strings.TrimSpace(st))
		if hang = slices.Contains(r.hang, r.calls); hang {
			if err := os.WriteFile(filepath.Join(req.Dir, "partial.txt"), []byte("wip\n"), 0o644); err != nil {
				return runner.Result{}, err
			}
		}
	}
	if !hang {
		return r.fake.Run(context.WithoutCancel(ctx), req)
	}
	if r.onHang != nil {
		r.onHang()
	}
	<-ctx.Done()
	return runner.Result{Status: runner.StatusCancelled, Error: ctx.Err().Error()}, nil
}

// ttrEnv sets up task t1 with the short attempt timeout, run by r.
func ttrEnv(t *testing.T, script runner.Script, maxAttempts int, r *ttrRunner) *env {
	t.Helper()
	e := setup(t, "test -f hello.txt", script, func(c *config.Config) {
		c.MaxAttempts = maxAttempts
		c.Runner.AttemptTimeout = config.Duration{Duration: ttrTimeout}
	})
	e.task(t, "t1")
	r.fake = e.fake
	e.p.Runner = r
	return e
}

// ttrScript has an implementer step for each of impls writing hello.txt with that content.
func ttrScript(verdicts []runner.Step, impls ...string) runner.Script {
	s := runner.Script{runner.RoleVerifier: verdicts}
	for _, text := range impls {
		s[runner.RoleImplementer] = append(s[runner.RoleImplementer], impl(map[string]string{"hello.txt": text}))
	}
	return s
}

// ttrWantRetry checks that the only attempt-timeout-retry event is for attempt n.
func ttrWantRetry(t *testing.T, e *env, n int) {
	t.Helper()
	evs := e.events(t, "t1", "attempt-timeout-retry")
	if len(evs) != 1 {
		t.Fatalf("attempt-timeout-retry events = %v, want 1\n%s", evs, e.out)
	}
	if ev := evs[0]; ev["attempt"] != float64(n) || ev["timeout"] != ttrTimeout.String() || ev["retry_timeout"] != (2*ttrTimeout).String() {
		t.Fatalf("attempt-timeout-retry = %v, want attempt %d, timeout %s, retry_timeout %s", ev, n, ttrTimeout, 2*ttrTimeout)
	}
}

func ttrWantNoRetry(t *testing.T, e *env) {
	t.Helper()
	if evs := e.events(t, "t1", "attempt-timeout-retry"); len(evs) != 0 {
		t.Fatalf("attempt-timeout-retry events = %v, want none\n%s", evs, e.out)
	}
}

// ttrWantBlocked checks that the task is blocked with exactly reason.
func ttrWantBlocked(t *testing.T, e *env, out Outcome, reason string) {
	t.Helper()
	task := e.storedTask(t, "t1")
	if out.Status != store.TaskBlocked || task.Status != store.TaskBlocked || task.Reason != reason {
		t.Fatalf("outcome = %+v, task = %s %q, want blocked with %q\n%s", out, task.Status, task.Reason, reason, e.out)
	}
}

func TestTimeoutRetryVerifiesWithOneMaxAttempt(t *testing.T) {
	t.Parallel()
	r := &ttrRunner{hang: []int{1}}
	e := ttrEnv(t, ttrScript([]runner.Step{verdict("pass")}, "hello\n"), 1, r)
	out := e.run(t, "t1")
	if out.Status != store.TaskVerified || out.Attempts != 1 {
		t.Fatalf("outcome = %+v, want verified after 1 counted attempt\n%s", out, e.out)
	}
	wantList(t, "attempts", e.attemptStatuses(t, "t1"), "implementer:timeout", "implementer:ok", "verifier:ok")
	ttrWantRetry(t, e, 1)
	if line := "t1 a1 implementer timed out after 20ms; retrying once with 40ms"; !strings.Contains(e.out.String(), line) {
		t.Fatalf("log lacks %q:\n%s", line, e.out)
	}
}

func TestTimeoutRetryThatTimesOutBlocks(t *testing.T) {
	t.Parallel()
	// Attempts are left: the second timeout blocks at once all the same.
	e := ttrEnv(t, runner.Script{}, 3, &ttrRunner{hang: []int{1, 2}})
	out := e.run(t, "t1")
	ttrWantBlocked(t, e, out, "implementer timed out after 40ms in attempt 2"+ttrRetriedBlock)
	wantList(t, "attempts", e.attemptStatuses(t, "t1"), "implementer:timeout", "implementer:timeout")
	ttrWantRetry(t, e, 1)
}

func TestTimeoutRetryStartsFromACleanWorktreeWithTheSavedPatch(t *testing.T) {
	t.Parallel()
	r := &ttrRunner{hang: []int{1}}
	e := ttrEnv(t, ttrScript([]runner.Step{verdict("pass")}, "hello\n"), 1, r)
	if out := e.run(t, "t1"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	evs := e.events(t, "t1", "worktree-saved")
	if len(evs) != 1 {
		t.Fatalf("worktree-saved events = %v, want 1\n%s", evs, e.out)
	}
	patch, _ := evs[0]["patch"].(string)
	if data, err := os.ReadFile(patch); err != nil || !strings.Contains(string(data), "+wip") {
		t.Fatalf("patch %q = %q, %v; want the work of the timed-out attempt", patch, data, err)
	}
	if len(r.prompts) != 2 || r.dirty[1] != "" {
		t.Fatalf("implementer calls = %d, worktree status at each start = %q; want 2 and a clean retry", len(r.prompts), r.dirty)
	}
	if !strings.Contains(r.prompts[1], "partial.txt") || !strings.Contains(r.prompts[1], "+wip") {
		t.Fatalf("the retry's prompt lacks the saved patch:\n%s", r.prompts[1])
	}
}

func TestTimeoutRetryKeepsTheFindingsOfTheTimedOutAttempt(t *testing.T) {
	t.Parallel()
	r := &ttrRunner{hang: []int{2}}
	// The first attempt fails the gate: it does not write hello.txt.
	e := ttrEnv(t, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"other.txt": "x\n"}), impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, 2, r)
	if out := e.run(t, "t1"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	ttrWantRetry(t, e, 2)
	if len(r.prompts) != 3 {
		t.Fatalf("implementer calls = %d, want 3\n%s", len(r.prompts), e.out)
	}
	var sections []string
	for i, p := range r.prompts[1:] {
		_, section, ok := strings.Cut(p, "## Findings from the previous attempt (fix every one)\n")
		section, _, _ = strings.Cut(section, "\n\n## ")
		if !ok || !strings.Contains(section, "test -f hello.txt") {
			t.Fatalf("prompt %d lacks the gate's finding:\n%s", i+2, p)
		}
		sections = append(sections, section)
	}
	if sections[0] != sections[1] {
		t.Fatalf("findings of the retry = %q, want those of the timed-out attempt %q", sections[1], sections[0])
	}
}

func TestTimeoutRetryHappensOncePerRunAndDoublesOneAttempt(t *testing.T) {
	t.Parallel()
	e := ttrEnv(t, ttrScript([]runner.Step{verdict("fail", "wrong greeting")}, "hi\n"), 2, &ttrRunner{hang: []int{1, 3}})
	out := e.run(t, "t1")
	// The attempt after the retry has the configured timeout again.
	ttrWantBlocked(t, e, out, "implementer timed out after 20ms in attempt 3"+ttrRetriedBlock)
	ttrWantRetry(t, e, 1)
}

func TestTimeoutRetryNotForAnInterruptedRun(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	r := &ttrRunner{hang: []int{1}, onHang: cancel}
	e := ttrEnv(t, runner.Script{}, 1, r)
	e.p.Cfg.Runner.AttemptTimeout = config.Duration{Duration: testenv.HangLimit(t)}
	out, err := e.p.Run(ctx, "t1")
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, e.out)
	}
	ttrWantBlocked(t, e, out, "interrupted")
	wantList(t, "attempts", e.attemptStatuses(t, "t1"), "implementer:cancelled")
	ttrWantNoRetry(t, e)
}

func TestTimeoutRetryNotForAVerifier(t *testing.T) {
	t.Parallel()
	e := ttrEnv(t, ttrScript(nil, "hello\n"), 1, &ttrRunner{hangVerifier: true})
	out := e.run(t, "t1")
	ttrWantBlocked(t, e, out, "verifier timed out after 20ms in attempt 1")
	wantList(t, "attempts", e.attemptStatuses(t, "t1"), "implementer:ok", "verifier:timeout")
	ttrWantNoRetry(t, e)
}

func TestTimeoutRetryReturnsAFailureToRecordTheEvent(t *testing.T) {
	t.Parallel()
	r := &ttrRunner{hang: []int{1}}
	e := ttrEnv(t, ttrScript([]runner.Step{verdict("pass")}, "hello\n"), 1, r)
	if _, err := e.p.Store.DB().Exec(`CREATE TRIGGER refuse_retry BEFORE INSERT ON events WHEN NEW.kind = 'attempt-timeout-retry'
		BEGIN SELECT RAISE(ABORT, 'retry refused'); END`); err != nil {
		t.Fatal(err)
	}
	_, err := e.p.Run(context.Background(), "t1")
	if err == nil || !strings.Contains(err.Error(), "retry refused") || !strings.Contains(err.Error(), "attempt 1 of t1 timed out") {
		t.Fatalf("Run error = %v, want one saying the retry of attempt 1 was not recorded\n%s", err, e.out)
	}
	if r.calls != 1 {
		t.Fatalf("implementer calls = %d, want no retry after the failure", r.calls)
	}
}
