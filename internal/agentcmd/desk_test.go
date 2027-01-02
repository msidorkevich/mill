package agentcmd

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

// dskSetup returns a desk and the Deps of a temporary store holding the tasks g1/a, g1/b and
// g1/c.
func dskSetup(t *testing.T) (*Desk, Deps) {
	t.Helper()
	ctx := context.Background()
	now := func() time.Time { return testAt }
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	pl := plan.Plan{Goal: "agents"}
	for _, id := range []string{"a", "b", "c"} {
		pl.Tasks = append(pl.Tasks, taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: "change " + id,
			Acceptance: []string{id + " changes"}, Owns: []string{}, Size: "S"})
	}
	raw, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	g, err := s.CreateGoal(ctx, "agents", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	return NewDesk(), Deps{Store: s, Now: now, Poll: time.Millisecond}
}

// dskCall is a call that runs in its own goroutine.
type dskCall struct {
	what     string
	returned chan struct{}
	err      error // set when returned is closed
}

func dskGo(what string, f func() error) *dskCall {
	c := &dskCall{what: what, returned: make(chan struct{})}
	go func() {
		defer close(c.returned)
		c.err = f()
	}()
	return c
}

func (c *dskCall) end() testenv.End { return testenv.End{What: c.what + " returned", C: c.returned} }

func (c *dskCall) wait(t *testing.T) error {
	t.Helper()
	testenv.Receive(t, c.what+" to return", c.returned)
	return c.err
}

// dskRun runs job for the first attempt of task at the desk.
func dskRun(ctx context.Context, k *Desk, d Deps, task string, job Job) *dskCall {
	return dskGo("Run of "+task, func() error {
		return Run(WithDesk(ctx, k), d, dskInput(task), 0, "", job)
	})
}

func dskInput(task string) Input { return Input{Task: task, Attempt: 1, Role: "implementer"} }

// dskWaiter is dskRun of an already queued command, whose id it returns once the job is at the
// desk.
func dskWaiter(t *testing.T, ctx context.Context, k *Desk, d Deps, task string, job Job) (*dskCall, int64) {
	t.Helper()
	id := queueInput(t, d, dskInput(task))
	c := dskRun(ctx, k, d, task, job)
	testenv.EventuallyUntil(t, "the job of "+task+" at the desk", func() bool { _, ok := k.Job(id); return ok }, c.end())
	return c, id
}

// dskClaim claims the command id as the executor does.
func dskClaim(t *testing.T, d Deps, id int64) store.Command {
	t.Helper()
	cmd, ok, err := d.Store.ClaimCommandPending(context.Background(), store.NewClaimer("run"), testAt,
		store.ClaimFilter{Kinds: []string{store.CommandAgent}, IDs: []int64{id}})
	if err != nil || !ok {
		t.Fatalf("claim of command %d = %v, %v; want it claimed", id, ok, err)
	}
	return cmd
}

// dskJob is a job of runner that says when it started and ends with end when it is released,
// or with an error when its context ends.
type dskJob struct {
	Job
	started, release chan struct{}
}

func dskNewJob(runner string, end End) dskJob {
	j := dskJob{started: make(chan struct{}), release: make(chan struct{})}
	j.Job = Job{Runner: runner, Run: func(ctx context.Context) (End, error) {
		close(j.started)
		select {
		case <-j.release:
			return end, nil
		case <-ctx.Done():
			return End{}, errors.New("the agent was killed")
		}
	}}
	return j
}

// dskExecute executes the command id and returns once its job j has started.
func dskExecute(t *testing.T, ctx context.Context, k *Desk, d Deps, id int64, j dskJob) *dskCall {
	t.Helper()
	cmd := dskClaim(t, d, id)
	c := dskGo("Execute", func() error { return k.Execute(ctx, d, cmd) })
	testenv.ReceiveUntil(t, "the attempt to start", j.started, c.end())
	return c
}

// dskNeverRun is a job whose attempt must not run.
func dskNeverRun(t *testing.T, runner string) Job {
	return Job{Runner: runner, Run: func(context.Context) (End, error) {
		t.Errorf("an attempt of %s ran", runner)
		return done, nil
	}}
}

// dskWantQueued checks that the command id is queued, unclaimed.
func dskWantQueued(t *testing.T, d Deps, id int64) {
	t.Helper()
	if c := command(t, d, id); c.State != store.CommandQueued || c.Holder != "" || !c.StartedAt.IsZero() {
		t.Errorf("command = %+v; want it queued and unclaimed", c)
	}
}

// dskWantSkipped checks that the command id was skipped because runner is paused.
func dskWantSkipped(t *testing.T, d Deps, id int64, runner string) {
	t.Helper()
	if c := command(t, d, id); c.State != store.CommandSkipped || !strings.Contains(c.Outcome, runner) || !strings.Contains(c.Outcome, "paused") {
		t.Errorf("command = %s, outcome %q; want skipped because %s is paused", c.State, c.Outcome, runner)
	}
}

func TestDeskOfAContext(t *testing.T) {
	t.Parallel()
	k := NewDesk()
	ctx := context.Background()
	if got := DeskFrom(ctx); got != nil {
		t.Errorf("DeskFrom of a plain context = %p; want nil", got)
	}
	ctx = WithDesk(ctx, k)
	if got := DeskFrom(ctx); got != k {
		t.Errorf("DeskFrom = %p; want %p", got, k)
	}
	if got := DeskFrom(WithDesk(ctx, nil)); got != nil {
		t.Errorf("DeskFrom after the desk was taken out = %p; want nil", got)
	}
}

func TestDeskRunsAnAttemptOnlyWhenItIsExecuted(t *testing.T) {
	t.Parallel()
	k, d := dskSetup(t)
	j := dskNewJob("claude", done)
	run := dskRun(context.Background(), k, d, "g1/a", j.Job)
	testenv.ReceiveUntil(t, "the wake-up for the registered job", k.Wake(), run.end())
	id := active(t, d).ID
	if got, ok := k.Job(id); !ok || got.Runner != "claude" {
		t.Errorf("Job(%d) = %+v, %v; want the registered job", id, got, ok)
	}
	dskWantQueued(t, d, id)
	select {
	case <-j.started:
		t.Fatal("the attempt started before Execute")
	case <-run.returned:
		t.Fatalf("Run = %v before Execute", run.err)
	default:
	}

	exec := dskExecute(t, context.Background(), k, d, id, j)
	if c := command(t, d, id); c.State != store.CommandRunning || c.StartedAt.IsZero() {
		t.Errorf("command during the attempt = %+v; want it started", c)
	}
	if _, ok := k.Job(id); ok {
		t.Error("the job of a running attempt still waits for a start")
	}
	close(j.release)
	if err := run.wait(t); err != nil {
		t.Errorf("Run = %v; want nil", err)
	}
	wantEnd(t, command(t, d, id), store.CommandDone, done.Outcome, done.ResultRef)
	if err := exec.wait(t); err != nil {
		t.Errorf("Execute = %v; want nil", err)
	}
	testenv.Receive(t, "the wake-up for the ended attempt", k.Wake())
}

func TestDeskReturnsTheErrorOfTheAttemptToItsWaiter(t *testing.T) {
	t.Parallel()
	k, d := dskSetup(t)
	boom := errors.New("worktree is gone")
	run, id := dskWaiter(t, context.Background(), k, d, "g1/a", Job{Run: func(context.Context) (End, error) { return End{}, boom }})
	if err := k.Execute(context.Background(), d, dskClaim(t, d, id)); !errors.Is(err, boom) {
		t.Errorf("Execute = %v; want %v", err, boom)
	}
	if err := run.wait(t); !errors.Is(err, boom) {
		t.Errorf("Run = %v; want %v", err, boom)
	}
	wantEnd(t, command(t, d, id), store.CommandFailed, boom.Error(), "")
}

func TestDeskCancellingAWaiterStopsOnlyItsAttempt(t *testing.T) {
	t.Parallel()
	k, d := dskSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ja, jb := dskNewJob("claude", done), dskNewJob("claude", done)
	runA, a := dskWaiter(t, ctx, k, d, "g1/a", ja.Job)
	runB, b := dskWaiter(t, context.Background(), k, d, "g1/b", jb.Job)
	execA := dskExecute(t, context.Background(), k, d, a, ja)
	execB := dskExecute(t, context.Background(), k, d, b, jb)

	cancel()
	if err := runA.wait(t); !errors.Is(err, context.Canceled) {
		t.Errorf("Run of the cancelled task = %v; want context.Canceled", err)
	}
	execA.wait(t)
	wantEnd(t, command(t, d, a), store.CommandFailed, "interrupted", "")

	if c := command(t, d, b); c.State != store.CommandRunning {
		t.Errorf("the other command is %s; want running", c.State)
	}
	close(jb.release)
	if err := errors.Join(runB.wait(t), execB.wait(t)); err != nil {
		t.Errorf("the other attempt = %v; want nil", err)
	}
	wantEnd(t, command(t, d, b), store.CommandDone, done.Outcome, done.ResultRef)
}

func TestDeskCancellingAQueuedWaiterLeavesItsCommandQueued(t *testing.T) {
	t.Parallel()
	for name, claimed := range map[string]bool{"queued": false, "claimed by the executor": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			k, d := dskSetup(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			run, id := dskWaiter(t, ctx, k, d, "g1/a", dskNeverRun(t, "claude"))
			var cmd store.Command
			if claimed {
				cmd = dskClaim(t, d, id)
			}
			cancel()
			if err := run.wait(t); !errors.Is(err, context.Canceled) {
				t.Errorf("Run = %v; want context.Canceled", err)
			}
			if _, ok := k.Job(id); ok {
				t.Error("the job of the cancelled waiter is still at the desk")
			}
			if claimed {
				if err := k.Execute(context.Background(), d, cmd); !errors.Is(err, ErrNotReady) {
					t.Errorf("Execute without a job = %v; want ErrNotReady", err)
				}
			}
			dskWantQueued(t, d, id)
		})
	}
}

func TestDeskEndOfTheExecutorStopsARunningAttempt(t *testing.T) {
	t.Parallel()
	k, d := dskSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	j := dskNewJob("claude", done)
	run, id := dskWaiter(t, context.Background(), k, d, "g1/a", j.Job)
	exec := dskExecute(t, ctx, k, d, id, j)
	cancel()
	if err := run.wait(t); !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v; want context.Canceled", err)
	}
	exec.wait(t)
	wantEnd(t, command(t, d, id), store.CommandFailed, "interrupted", "")
}

func TestDeskExecutorEndedBeforeTheStartKeepsTheJob(t *testing.T) {
	t.Parallel()
	k, d := dskSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	run, id := dskWaiter(t, context.Background(), k, d, "g1/a", dskNeverRun(t, "claude"))
	if err := k.Execute(ctx, d, dskClaim(t, d, id)); !errors.Is(err, context.Canceled) {
		t.Errorf("Execute = %v; want context.Canceled", err)
	}
	dskWantQueued(t, d, id)
	if _, ok := k.Job(id); !ok {
		t.Error("the job left the desk; want it registered")
	}
	k.Close(nil)
	if err := run.wait(t); err == nil {
		t.Error("Run = nil after Close; want an error")
	}
}

func TestDeskExpiredLoginPausesOnlyItsRunner(t *testing.T) {
	t.Parallel()
	k, d := dskSetup(t)
	expired := dskNewJob("claude", End{State: store.CommandFailed, Outcome: "login expired", PauseRunner: "claude"})
	other := dskNewJob("codex", done)
	runA, a := dskWaiter(t, context.Background(), k, d, "g1/a", expired.Job)
	runB, b := dskWaiter(t, context.Background(), k, d, "g1/b", dskNeverRun(t, "claude"))
	runC, c := dskWaiter(t, context.Background(), k, d, "g1/c", other.Job)
	execA := dskExecute(t, context.Background(), k, d, a, expired)
	close(expired.release)
	if err := runA.wait(t); err != nil {
		t.Errorf("Run of the attempt that ended = %v; want nil", err)
	}
	if !k.Paused("claude") || k.Paused("codex") {
		t.Errorf("paused: claude %v, codex %v; want only claude when the waiter returns", k.Paused("claude"), k.Paused("codex"))
	}
	execA.wait(t)
	wantEnd(t, command(t, d, a), store.CommandFailed, "login expired", "")
	if err := runB.wait(t); !errors.Is(err, ErrPaused) {
		t.Errorf("Run of the queued attempt = %v; want ErrPaused", err)
	}
	dskWantSkipped(t, d, b, "claude")

	// The waiter of the other runner still waits, and its attempt can run.
	if _, ok := k.Job(c); !ok {
		t.Fatal("the job of the other runner left the desk")
	}
	dskWantQueued(t, d, c)
	execC := dskExecute(t, context.Background(), k, d, c, other)
	close(other.release)
	if err := errors.Join(runC.wait(t), execC.wait(t)); err != nil {
		t.Errorf("the attempt of the other runner = %v; want nil", err)
	}
}

func TestDeskPauseRefusesLaterWaitersUntilItIsResumed(t *testing.T) {
	t.Parallel()
	for name, runner := range map[string]string{"one runner": "claude", "every runner": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			k, d := dskSetup(t)
			k.Pause(runner)
			id := queueInput(t, d, dskInput("g1/a"))
			if err := dskRun(context.Background(), k, d, "g1/a", dskNeverRun(t, "claude")).wait(t); !errors.Is(err, ErrPaused) {
				t.Errorf("Run while paused = %v; want ErrPaused", err)
			}
			dskWantSkipped(t, d, id, "claude")

			k.Resume(runner)
			if k.Paused("claude") {
				t.Error("claude is still paused after Resume")
			}
			run, id := dskWaiter(t, context.Background(), k, d, "g1/a", Job{Runner: "claude", Run: func(context.Context) (End, error) { return done, nil }})
			if err := errors.Join(k.Execute(context.Background(), d, dskClaim(t, d, id)), run.wait(t)); err != nil {
				t.Errorf("the attempt after Resume = %v; want nil", err)
			}
		})
	}
}

func TestDeskPauseLetsARunningAttemptGoOn(t *testing.T) {
	t.Parallel()
	k, d := dskSetup(t)
	j := dskNewJob("claude", done)
	run, id := dskWaiter(t, context.Background(), k, d, "g1/a", j.Job)
	exec := dskExecute(t, context.Background(), k, d, id, j)
	k.Pause("")
	close(j.release)
	if err := errors.Join(run.wait(t), exec.wait(t)); err != nil {
		t.Errorf("the running attempt = %v; want nil", err)
	}
	wantEnd(t, command(t, d, id), store.CommandDone, done.Outcome, done.ResultRef)
}

func TestDeskPauseSkipsACommandTheExecutorHasClaimed(t *testing.T) {
	t.Parallel()
	k, d := dskSetup(t)
	run, id := dskWaiter(t, context.Background(), k, d, "g1/a", dskNeverRun(t, "claude"))
	cmd := dskClaim(t, d, id)
	k.Pause("claude")
	if err := run.wait(t); !errors.Is(err, ErrPaused) {
		t.Errorf("Run = %v; want ErrPaused", err)
	}
	if err := k.Execute(context.Background(), d, cmd); !errors.Is(err, ErrPaused) {
		t.Errorf("Execute = %v; want ErrPaused", err)
	}
	dskWantSkipped(t, d, id, "claude")
}

func TestDeskCloseReturnsQueuedWaitersAndKeepsTheirCommands(t *testing.T) {
	t.Parallel()
	k, d := dskSetup(t)
	j := dskNewJob("claude", done)
	runA, a := dskWaiter(t, context.Background(), k, d, "g1/a", j.Job)
	runB, b := dskWaiter(t, context.Background(), k, d, "g1/b", dskNeverRun(t, "claude"))
	exec := dskExecute(t, context.Background(), k, d, a, j)
	gone := errors.New("the scheduler stopped")
	k.Close(gone)
	if err := runB.wait(t); !errors.Is(err, gone) {
		t.Errorf("Run of the queued attempt = %v; want %v", err, gone)
	}
	dskWantQueued(t, d, b)

	c := queueInput(t, d, dskInput("g1/c"))
	if err := dskRun(context.Background(), k, d, "g1/c", dskNeverRun(t, "claude")).wait(t); !errors.Is(err, gone) {
		t.Errorf("Run at a closed desk = %v; want %v", err, gone)
	}
	dskWantQueued(t, d, c)

	close(j.release)
	if err := errors.Join(runA.wait(t), exec.wait(t)); err != nil {
		t.Errorf("the running attempt = %v; want nil", err)
	}
}

func TestDeskNotReadyQueuesTheCommandAgainAndKeepsTheJob(t *testing.T) {
	t.Parallel()
	k, d := dskSetup(t)
	runs := 0
	run, id := dskWaiter(t, context.Background(), k, d, "g1/a", Job{Run: func(context.Context) (End, error) {
		if runs++; runs == 1 {
			return End{}, ErrNotReady
		}
		return done, nil
	}})
	if err := k.Execute(context.Background(), d, dskClaim(t, d, id)); !errors.Is(err, ErrNotReady) {
		t.Errorf("Execute = %v; want ErrNotReady", err)
	}
	dskWantQueued(t, d, id)
	if _, ok := k.Job(id); !ok {
		t.Fatal("the job left the desk; want it registered")
	}
	if err := errors.Join(k.Execute(context.Background(), d, dskClaim(t, d, id)), run.wait(t)); err != nil || runs != 2 {
		t.Errorf("second Execute = %v after %d runs; want nil after 2", err, runs)
	}
	wantEnd(t, command(t, d, id), store.CommandDone, done.Outcome, done.ResultRef)
}

// What happens to a waiter while its attempt finds out that it may not start takes effect
// when the command is queued again.
func TestDeskNotReadyRefusesAWaiterThatCanNoLongerStart(t *testing.T) {
	t.Parallel()
	gone := errors.New("the scheduler stopped")
	for name, tc := range map[string]struct {
		during  func(k *Desk, cancel func())
		want    error
		skipped bool
	}{
		"cancelled": {func(_ *Desk, cancel func()) { cancel() }, context.Canceled, false},
		"closed":    {func(k *Desk, _ func()) { k.Close(gone) }, gone, false},
		"paused":    {func(k *Desk, _ func()) { k.Pause("claude") }, ErrPaused, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			k, d := dskSetup(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			run, id := dskWaiter(t, ctx, k, d, "g1/a", Job{Runner: "claude", Run: func(context.Context) (End, error) {
				tc.during(k, cancel)
				return End{}, ErrNotReady
			}})
			if err := k.Execute(context.Background(), d, dskClaim(t, d, id)); !errors.Is(err, ErrNotReady) {
				t.Errorf("Execute = %v; want ErrNotReady", err)
			}
			if err := run.wait(t); !errors.Is(err, tc.want) {
				t.Errorf("Run = %v; want %v", err, tc.want)
			}
			if tc.skipped {
				dskWantSkipped(t, d, id, "claude")
			} else {
				dskWantQueued(t, d, id)
			}
		})
	}
}

func TestDeskWaiterReturnsWhenItsCommandIsSuperseded(t *testing.T) {
	t.Parallel()
	k, d := dskSetup(t)
	run, id := dskWaiter(t, context.Background(), k, d, "g1/a", dskNeverRun(t, "claude"))
	if _, err := d.Store.SkipQueuedAgents(context.Background(), "g1/a", 0, superseded, testAt); err != nil {
		t.Fatal(err)
	}
	if err := run.wait(t); err == nil || !strings.Contains(err.Error(), superseded) {
		t.Errorf("Run = %v; want an error saying it was superseded", err)
	}
	if _, ok := k.Job(id); ok {
		t.Error("the job of an ended command is still at the desk")
	}
}

func TestDeskRefusesASecondJobForACommand(t *testing.T) {
	t.Parallel()
	k, d := dskSetup(t)
	first, id := dskWaiter(t, context.Background(), k, d, "g1/a", Job{Run: func(context.Context) (End, error) { return done, nil }})
	if err := dskRun(context.Background(), k, d, "g1/a", dskNeverRun(t, "claude")).wait(t); err == nil {
		t.Error("the second Run = nil; want an error")
	}
	if err := errors.Join(k.Execute(context.Background(), d, dskClaim(t, d, id)), first.wait(t)); err != nil {
		t.Errorf("the first attempt = %v; want nil", err)
	}
}
