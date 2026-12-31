package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// authPauseRunner wraps the fake runner: a call for a task in hold waits for its channel to be
// closed, a task in work gets a file written into its worktree first (uncommitted agent work),
// and every agent start and auth result is recorded in order.
type authPauseRunner struct {
	fake *runner.Fake
	hold map[string]chan struct{}
	work map[string]string // task id -> file name

	mu     sync.Mutex
	events []string // "start <task> <role>" / "auth <task>"
}

func (r *authPauseRunner) Name() string { return r.fake.Name() }

func (r *authPauseRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	r.mu.Lock()
	r.events = append(r.events, "start "+req.TaskID+" "+string(req.Role))
	r.mu.Unlock()
	if ch, ok := r.hold[req.TaskID]; ok {
		select {
		case <-ch:
		case <-ctx.Done():
		}
	}
	if f, ok := r.work[req.TaskID]; ok && req.Role == runner.RoleImplementer {
		if err := os.WriteFile(filepath.Join(req.Dir, f), []byte("work\n"), 0o644); err != nil {
			return runner.Result{}, err
		}
	}
	res, err := r.fake.Run(ctx, req)
	if res.Status == runner.StatusAuth {
		r.mu.Lock()
		r.events = append(r.events, "auth "+req.TaskID)
		r.mu.Unlock()
	}
	return res, err
}

func (r *authPauseRunner) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

// authPauseWait waits until cond holds, failing at once when end, what makes it hold, has
// ended first.
func authPauseWait(t *testing.T, what string, cond func() bool, end testenv.End) {
	t.Helper()
	testenv.EventuallyUntil(t, what, cond, end)
}

func authPauseStarted(r *authPauseRunner, id string) bool {
	for _, ev := range r.snapshot() {
		if strings.HasPrefix(ev, "start "+id+" ") {
			return true
		}
	}
	return false
}

// authPauseGateRunning reports whether the gate command of task id is running.
func authPauseGateRunning(t *testing.T, s *store.Store, id string) bool {
	t.Helper()
	cs, err := s.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		if c.TaskID == id && c.Kind == store.CommandGate && c.State == store.CommandRunning {
			return true
		}
	}
	return false
}

func authPauseImpl(file string) runner.Step {
	return runner.Step{
		Output: json.RawMessage(`{"summary":"wrote ` + file + `","files_changed":[],"notes":""}`),
		Files:  map[string]string{file: "x\n"},
	}
}

func authPausePass() runner.Step {
	return runner.Step{Output: json.RawMessage(`{"verdict":"pass","summary":"ok","findings":[]}`)}
}

func TestAuthPauseStopsNewAgentsLetsGatesFinishAndLeavesTasksPending(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, goal := newGoal(t, task{id: "g"}, task{id: "a"}, task{id: "b"}, task{id: "c"})
	g, a, b, c := store.TaskID(goal, "g"), store.TaskID(goal, "a"), store.TaskID(goal, "b"), store.TaskID(goal, "c")
	out := &syncBuf{}
	p := newPipeline(t, s, runner.FakeScript{}, out)
	// g's gate waits for the marker, so it is still running when the logins expire.
	marker := filepath.Join(t.TempDir(), "gate-go")
	p.Cfg.CheckCmd = "while [ ! -f '" + marker + "' ]; do sleep 0.01; done"
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.Local)
	clock := func() time.Time { return now }
	p.Now = clock

	holdA, holdB := make(chan struct{}), make(chan struct{})
	r1 := &authPauseRunner{
		fake: runner.NewFake(runner.FakeScript{Tasks: map[string]runner.Script{
			g: {runner.RoleImplementer: {authPauseImpl("g.go")}, runner.RoleVerifier: {authPausePass()}},
			a: {runner.RoleImplementer: {{AuthError: "Failed to authenticate"}}},
			b: {runner.RoleImplementer: {{AuthError: "Failed to authenticate"}}},
			c: {runner.RoleImplementer: {authPauseImpl("c.go")}, runner.RoleVerifier: {authPausePass()}},
		}}),
		hold: map[string]chan struct{}{a: holdA, b: holdB},
		work: map[string]string{a: "a.go", b: "b.go"},
	}
	p.Runner = r1
	sch := &Scheduler{Store: s, MaxParallel: 2, MaxInFlight: 3, RunTask: p.Run, Gates: pipelineGates(p), Out: out, Now: clock, Sleep: pollSleep}

	type runOut struct {
		res Result
		err error
	}
	ch := make(chan runOut, 1)
	ended := swsGo("Scheduler.RunGoal returned", func() {
		res, err := sch.RunGoal(ctx, goal, Options{})
		ch <- runOut{res, err}
	})

	// g and a start; g enters its gate and frees its agent slot for b. a and b hold their
	// agents; three tasks are in flight, so c waits.
	authPauseWait(t, "g in its gate", func() bool { return status(t, s, g).Phase == store.PhaseGateWait && authPauseGateRunning(t, s, g) }, ended)
	authPauseWait(t, "a and b running their agents", func() bool { return authPauseStarted(r1, a) && authPauseStarted(r1, b) }, ended)

	close(holdA)
	waitTaskStatus(t, s, a, store.TaskPending, ended)
	close(holdB) // b's agent was already running: it finishes, with its own auth result
	waitTaskStatus(t, s, b, store.TaskPending, ended)
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	ro := testenv.ReceiveUntil(t, "the end of the run", ch, ended)
	var ae *AuthError
	if !errors.As(ro.err, &ae) || ae.Runner != "fake" {
		t.Fatalf("RunGoal error = %v, want an AuthError for the fake runner", ro.err)
	}
	want := "the fake login expired: run `claude auth login`, then `mill run " + goal + "`"
	if ro.err.Error() != want {
		t.Fatalf("error = %q, want %q", ro.err, want)
	}

	// No agent started after the first auth result: g's verifier and c never ran.
	evs := r1.snapshot()
	first := -1
	for i, ev := range evs {
		if strings.HasPrefix(ev, "auth ") {
			first = i
			break
		}
	}
	if first < 0 {
		t.Fatalf("no auth result recorded: %v", evs)
	}
	for _, ev := range evs[first:] {
		if strings.HasPrefix(ev, "start ") {
			t.Fatalf("an agent started after the first auth result: %v", evs)
		}
	}
	// The running gate finished (and passed) before the run ended.
	if !strings.Contains(out.String(), g+" a1 gate      ok") {
		t.Fatalf("g's gate did not finish:\n%s", out)
	}
	for _, id := range []string{a, b, g, c} {
		tk := status(t, s, id)
		if tk.Status != store.TaskPending {
			t.Errorf("%s = %+v, want pending", id, tk)
		}
	}
	for _, id := range []string{a, b} {
		if tk := status(t, s, id); tk.Reason != pipeline.AuthReason("fake") {
			t.Errorf("%s reason = %q", id, tk.Reason)
		}
		as, err := s.Attempts(ctx, id)
		if err != nil || len(as) != 1 || as[0].Status != "auth" {
			t.Errorf("%s attempts = %+v, %v; want one auth attempt", id, as, err)
		}
	}
	if gl := goalStatus(t, s, goal); gl.Status != store.GoalBlocked || gl.Reason != pipeline.AuthReason("fake") {
		t.Errorf("goal = %+v", gl)
	}
	if n := strings.Count(out.String(), "login expired:"); n != 0 {
		t.Errorf("the scheduler printed the login message %d time(s); the caller prints it:\n%s", n, out)
	}

	// The agent's work was committed on the task branch; nothing is left uncommitted.
	for id, f := range map[string]string{a: "a.go", b: "b.go"} {
		br, err := s.GetBranch(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := gitx.Run(ctx, br.Worktree, "show", br.HeadSHA+":"+f); err != nil || strings.TrimSpace(got) != "work" {
			t.Errorf("%s: %s at the branch head = %q, %v", id, f, got, err)
		}
		if changed, err := gitx.HasChanges(ctx, br.Worktree); err != nil || changed {
			t.Errorf("%s worktree has uncommitted changes (%v, %v)", id, changed, err)
		}
	}

	// A later run has the full attempt count: with max_attempts 2, a and b fail their first
	// attempt and are verified on the second.
	p.Cfg.MaxAttempts = 2
	fail := runner.Step{Error: "the agent gave up"}
	p.Runner = runner.NewFake(runner.FakeScript{Tasks: map[string]runner.Script{
		g: {runner.RoleImplementer: {authPauseImpl("g.go")}, runner.RoleVerifier: {authPausePass()}},
		a: {runner.RoleImplementer: {fail, authPauseImpl("a2.go")}, runner.RoleVerifier: {authPausePass()}},
		b: {runner.RoleImplementer: {fail, authPauseImpl("b2.go")}, runner.RoleVerifier: {authPausePass()}},
		c: {runner.RoleImplementer: {authPauseImpl("c.go")}, runner.RoleVerifier: {authPausePass()}},
	}})
	res, err := sch.RunGoal(ctx, goal, Options{})
	if err != nil || res.Status != store.GoalDone {
		t.Fatalf("second run = %+v, %v\n%s", res, err, out)
	}
	for _, id := range []string{a, b} {
		if n := implementerAttempts(t, s, id); n != 3 {
			t.Errorf("%s implementer attempts = %d, want 3 (1 auth + 2 in the second run)", id, n)
		}
	}
}

func TestAuthPauseTaskWaitingForAgentSlotGoesBackToPending(t *testing.T) {
	t.Parallel()
	slots := newAgentSlots(1)
	held := &taskSlot{slots: slots}
	if err := held.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	waiting := &taskSlot{slots: slots}
	errc := make(chan error, 1)
	ended := swsGo("the waiting Acquire returned", func() { errc <- waiting.Acquire(context.Background()) })
	authPauseWait(t, "the second task to wait for a slot", func() bool {
		slots.mu.Lock()
		defer slots.mu.Unlock()
		return slots.waiting == 1
	}, ended)
	held.PauseAgents()
	if err := testenv.ReceiveUntil(t, "the waiting Acquire to return after the pause", errc, ended); !errors.Is(err, pipeline.ErrAgentsPaused) {
		t.Fatalf("Acquire = %v, want ErrAgentsPaused", err)
	}
	held.Release()
	if slots.tryTake("") {
		t.Fatal("a new task took an agent slot after the pause")
	}
}
