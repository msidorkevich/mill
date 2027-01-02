package scheduler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

// task is a plan entry: id, owns, depends_on.
type task struct {
	id   string
	owns []string
	deps []string
}

// newGoal stores an approved goal with the given tasks and returns the store and goal id.
func newGoal(t *testing.T, tasks ...task) (*store.Store, string) {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	p := plan.Plan{Goal: "goal", Assumptions: []string{}}
	for _, x := range tasks {
		owns, deps := x.owns, x.deps
		if owns == nil {
			owns = []string{x.id + ".go"}
		}
		if deps == nil {
			deps = []string{}
		}
		p.Tasks = append(p.Tasks, taskspec.Spec{ID: x.id, Title: x.id, Kind: "implement", Spec: "do " + x.id,
			Acceptance: []string{"works"}, Checks: []string{}, Owns: owns, Size: "S", DependsOn: deps})
	}
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, p); err != nil {
		t.Fatal(err)
	}
	return s, g.ID
}

// agentPart runs fn as the agent of task id, on the runner "fake", the way the pipeline does:
// through an agent command that a run starts at its desk under an agent slot. ran is false when
// fn was not called, and err says why then: agentcmd.ErrPaused or the end of ctx or the run.
func agentPart(ctx context.Context, s *store.Store, id string, fn func(ctx context.Context) error) (ran bool, err error) {
	err = agentcmd.Run(ctx, agentcmd.Deps{Store: s, Poll: time.Millisecond}, agentcmd.Input{Task: id, Attempt: 1, Role: "implementer"}, 0, "test",
		agentcmd.Job{Runner: "fake", Run: func(ctx context.Context) (agentcmd.End, error) {
			ran = true
			return agentcmd.End{State: store.CommandDone}, fn(ctx)
		}})
	return ran, err
}

// notStarted is how a task whose agent did not start ends, as in the pipeline: pending when its
// runner is paused, blocked as interrupted otherwise.
func notStarted(err error) (status, reason string) {
	if errors.Is(err, agentcmd.ErrPaused) {
		return store.TaskPending, pipeline.AuthReason("fake")
	}
	return store.TaskBlocked, "interrupted"
}

// fake is a RunTask that writes statuses through the store like the pipeline does and records
// what ran when. Its agent part runs as an agent command (agentPart), so what it records is
// what agents ran. Tasks listed in hold wait for a status on their release channel (or for ctx
// to end, which blocks them as interrupted); others end at once with decide's status.
type fake struct {
	s       *store.Store
	decide  func(id string) (status, reason string, err error)
	hold    map[string]bool
	release map[string]chan string
	started chan string // every agent start, buffered
	// limits makes a task's next run end rate limited with this reset time (zero = unknown).
	limits map[string]time.Time

	mu        sync.Mutex
	running   []string
	maxActive int
	overlaps  [][2]string // pairs that ran at the same time
	events    []string    // "start <id>" / "end <id>"
	seen      []string    // status in the store when RunTask was called
}

func newFake(s *store.Store, hold ...string) *fake {
	f := &fake{s: s, hold: map[string]bool{}, release: map[string]chan string{}, started: make(chan string, 100), limits: map[string]time.Time{}}
	for _, id := range hold {
		f.hold[id] = true
		f.release[id] = make(chan string, 1)
	}
	return f
}

func (f *fake) run(ctx context.Context, id string) (pipeline.Outcome, error) {
	bg := context.WithoutCancel(ctx)
	t, err := f.s.GetTask(bg, id)
	if err != nil {
		return pipeline.Outcome{}, err
	}
	f.mu.Lock()
	f.seen = append(f.seen, id+"="+t.Status)
	f.mu.Unlock()
	if err := f.s.SetTaskStatus(bg, id, store.TaskRunning, store.PhaseImplement, ""); err != nil {
		return pipeline.Outcome{}, err
	}
	var out pipeline.Outcome
	var runErr error
	ran, err := agentPart(ctx, f.s, id, func(ctx context.Context) error {
		out, runErr = f.agent(ctx, id)
		return nil
	})
	if !ran {
		out.Status, out.Reason = notStarted(err)
	}
	if err := f.s.SetTaskStatus(bg, id, out.Status, "", out.Reason); err != nil {
		return pipeline.Outcome{}, err
	}
	return out, runErr
}

// agent is the agent of a run of task id.
func (f *fake) agent(ctx context.Context, id string) (pipeline.Outcome, error) {
	f.mu.Lock()
	for _, r := range f.running {
		f.overlaps = append(f.overlaps, [2]string{r, id})
	}
	f.running = append(f.running, id)
	f.maxActive = max(f.maxActive, len(f.running))
	f.events = append(f.events, "start "+id)
	f.mu.Unlock()
	f.started <- id

	status, reason := store.TaskVerified, ""
	var runErr error
	f.mu.Lock()
	resets, limited := f.limits[id]
	delete(f.limits, id)
	f.mu.Unlock()
	if limited {
		status, reason = store.TaskBlocked, "rate limited: the five_hour usage limit was reached"
	} else if f.hold[id] {
		select {
		case status = <-f.release[id]:
		case <-ctx.Done():
			status, reason = store.TaskBlocked, "interrupted"
		}
	} else if f.decide != nil {
		status, reason, runErr = f.decide(id)
	}

	f.mu.Lock()
	f.running = slices.DeleteFunc(f.running, func(r string) bool { return r == id })
	f.events = append(f.events, "end "+id)
	f.mu.Unlock()
	return pipeline.Outcome{Status: status, Reason: reason, RateLimited: limited, ResetsAt: resets}, runErr
}

// waitStart returns the next started task id.
func (f *fake) waitStart(t *testing.T) string {
	t.Helper()
	return testenv.Receive(t, "a task to start", f.started)
}

// waitStartUntil is waitStart that fails at once, naming end, when end.C is closed before a
// task starts.
func (f *fake) waitStartUntil(t *testing.T, end testenv.End) string {
	t.Helper()
	return testenv.ReceiveUntil(t, "a task to start", f.started, end)
}

func (f *fake) index(ev string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Index(f.events, ev)
}

// pollSleep is an injected Sleep that waits one millisecond whatever it is asked for, so a
// test never waits on DefaultPollInterval.
func pollSleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type runResult struct {
	res Result
	err error
}

func runAsync(ctx context.Context, sch *Scheduler, goalID string, o Options) chan runResult {
	ch, _ := swsRunGoal(ctx, sch, goalID, o)
	return ch
}

// swsGo runs fn in a goroutine and returns an End named what that closes once fn has
// returned, for waits on something only fn produces.
func swsGo(what string, fn func()) testenv.End {
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		fn()
	}()
	return testenv.End{What: what, C: ended}
}

// swsRunGoal is runAsync that also returns the End of the goroutine running RunGoal: it
// closes once RunGoal has returned and its result is on the channel.
func swsRunGoal(ctx context.Context, sch *Scheduler, goalID string, o Options) (chan runResult, testenv.End) {
	ch := make(chan runResult, 1)
	end := swsGo("Scheduler.RunGoal returned", func() {
		r, err := sch.RunGoal(ctx, goalID, o)
		ch <- runResult{r, err}
	})
	return ch, end
}

// wait returns the result of a RunGoal started by runAsync. If it does not arrive before the
// test's deadline, it fails with the output of each diag function (log, task states).
func wait(t *testing.T, ch chan runResult, diag ...func() string) runResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-testenv.HangContext(t).Done():
		var b strings.Builder
		for _, d := range diag {
			b.WriteString(d())
			b.WriteString("\n")
		}
		t.Fatalf("timed out waiting for RunGoal\n%s", b.String())
		return runResult{}
	}
}

// taskStates describes the status of each task id, for failure messages.
func taskStates(s *store.Store, ids ...string) string {
	var b strings.Builder
	for _, id := range ids {
		tk, err := s.GetTask(context.Background(), id)
		if err != nil {
			fmt.Fprintf(&b, "task %s: %v\n", id, err)
			continue
		}
		fmt.Fprintf(&b, "task %s: %s\n", id, tk.Status)
	}
	return b.String()
}

func status(t *testing.T, s *store.Store, id string) store.Task {
	t.Helper()
	tk, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func TestDependenciesRunBeforeDependents(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "c", deps: []string{"a", "b"}}, task{id: "b", deps: []string{"a"}}, task{id: "a"})
	f := newFake(s)
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 3, RunTask: f.run, Out: out, Sleep: pollSleep}
	res, err := sch.RunGoal(context.Background(), g, Options{})
	if err != nil || res.Status != store.GoalDone || res.Reason != "" {
		t.Fatalf("RunGoal = %+v, %v", res, err)
	}
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	if f.index("end "+a) > f.index("start "+b) || f.index("end "+b) > f.index("start "+c) || f.index("start "+c) < 0 {
		t.Fatalf("order: %v", f.events)
	}
	if gl, _ := s.GetGoal(context.Background(), g); gl.Status != store.GoalDone {
		t.Fatalf("goal = %+v", gl)
	}
	for _, want := range []string{a + ": started", c + ": started", "goal " + g + ": done"} {
		if !strings.Contains(out.String(), want+"\n") {
			t.Errorf("output missing %q:\n%s", want, out.String())
		}
	}
	// The pipeline logs "<task>: verified at <sha> (...)"; the scheduler adds no second line.
	if strings.Contains(out.String(), ": verified") {
		t.Errorf("the scheduler logged a verified line:\n%s", out.String())
	}
}

func TestRunsIndependentTasksConcurrentlyUpToMaxParallel(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c"}, task{id: "d"})
	ids := []string{store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c"), store.TaskID(g, "d")}
	f := newFake(s, ids...)
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})

	// Two tasks are running at the same time before either is released.
	first := []string{f.waitStartUntil(t, ended), f.waitStartUntil(t, ended)}
	slices.Sort(first)
	if !slices.Equal(first, ids[:2]) {
		t.Fatalf("first starts = %v, want plan order %v", first, ids[:2])
	}
	for _, id := range ids {
		if id != ids[0] && id != ids[1] {
			f.waitStartUntil(t, ended) // the next one starts only after a release below
		}
		f.release[id] <- store.TaskVerified
	}
	r := wait(t, ch)
	if r.err != nil || r.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v", r)
	}
	if f.maxActive != 2 {
		t.Fatalf("max concurrent = %d, want 2", f.maxActive)
	}
}

func TestOverlappingOwnsNeverRunTogether(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t,
		task{id: "a", owns: []string{"pkg/**"}},
		task{id: "b", owns: []string{"docs/x.md", "pkg/b.go"}},
		task{id: "c", owns: []string{"other/**"}})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	f := newFake(s, a, b, c)
	sch := &Scheduler{Store: s, MaxParallel: 3, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})

	first := []string{f.waitStartUntil(t, ended), f.waitStartUntil(t, ended)}
	slices.Sort(first)
	if !slices.Equal(first, []string{a, c}) {
		t.Fatalf("first starts = %v, want a and c (b overlaps a)", first)
	}
	f.release[a] <- store.TaskVerified
	if got := f.waitStartUntil(t, ended); got != b {
		t.Fatalf("after a: started %s, want b", got)
	}
	f.release[b] <- store.TaskVerified
	f.release[c] <- store.TaskVerified
	if r := wait(t, ch); r.err != nil || r.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v", r)
	}
	for _, p := range f.overlaps {
		if (p[0] == a && p[1] == b) || (p[0] == b && p[1] == a) {
			t.Fatalf("a and b ran together: %v", f.overlaps)
		}
	}
	if len(f.overlaps) < 2 {
		t.Fatalf("independent tasks did not overlap: %v", f.overlaps)
	}
}

func TestBlockedDependencyLeavesDependentsPendingAndGoalBlocked(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}}, task{id: "c", deps: []string{"b"}},
		task{id: "d"}, task{id: "e"})
	a, b, c, d, e := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c"), store.TaskID(g, "d"), store.TaskID(g, "e")
	f := newFake(s)
	f.decide = func(id string) (string, string, error) {
		switch id {
		case a:
			return store.TaskBlocked, "gate failed after 3 attempts", nil
		case e:
			// The pipeline marks the task failed before returning its error.
			return store.TaskFailed, "mill error: disk full", errors.New("disk full")
		}
		return store.TaskVerified, "", nil
	}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Out: out, Sleep: pollSleep}
	res, err := sch.RunGoal(context.Background(), g, Options{})
	if err != nil || res.Status != store.GoalBlocked {
		t.Fatalf("RunGoal = %+v, %v", res, err)
	}
	for _, want := range []string{a + " blocked (gate failed after 3 attempts)", e + " failed (mill error: disk full)",
		"waiting: " + b + " (needs " + a + "), " + c + " (needs " + b + ")"} {
		if !strings.Contains(res.Reason, want) {
			t.Errorf("reason %q lacks %q", res.Reason, want)
		}
	}
	if strings.Contains(res.Reason, d) {
		t.Errorf("reason names verified task d: %q", res.Reason)
	}
	for id, want := range map[string]string{a: store.TaskBlocked, b: store.TaskPending, c: store.TaskPending, d: store.TaskVerified, e: store.TaskFailed} {
		if got := status(t, s, id).Status; got != want {
			t.Errorf("%s = %s, want %s", id, got, want)
		}
	}
	gl, _ := s.GetGoal(context.Background(), g)
	if gl.Status != store.GoalBlocked || gl.Reason != res.Reason {
		t.Fatalf("goal = %+v", gl)
	}
	// The fake logs no pipeline line, so the scheduler's blocked line is absent here; see
	// TestBlockedTaskIsLoggedOnceByPipeline.
	for _, want := range []string{e + ": mill error: disk full", "goal " + g + ": blocked: "} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q:\n%s", want, out.String())
		}
	}
}

func TestDraftAndDoneGoalsAreRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"})
	draft, err := s.CreateGoal(ctx, "draft", nil)
	if err != nil {
		t.Fatal(err)
	}
	f := newFake(s)
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Sleep: pollSleep}
	if _, err := sch.RunGoal(ctx, draft.ID, Options{}); err == nil || !strings.Contains(err.Error(), "draft") ||
		!strings.Contains(err.Error(), "mill plan approve "+draft.ID) {
		t.Fatalf("draft: %v", err)
	}
	storetest.SetStatus(t, s, g+"/a", store.TaskVerified)
	if err := s.SetGoalStatus(ctx, g, store.GoalDone, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := sch.RunGoal(ctx, g, Options{}); err == nil || !strings.Contains(err.Error(), "already done") {
		t.Fatalf("done: %v", err)
	}
	if len(f.events) != 0 {
		t.Fatalf("tasks ran: %v", f.events)
	}
	if gl, _ := s.GetGoal(ctx, draft.ID); gl.Status != store.GoalDraft {
		t.Fatalf("draft goal changed: %+v", gl)
	}
}

func TestCancelStopsStartsWaitsAndRequeuesInterruptedTasks(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c"}, task{id: "d", deps: []string{"a"}})
	a, b, c, d := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c"), store.TaskID(g, "d")
	f := newFake(s, a, b, c)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunGoal(ctx, sch, g, Options{})
	f.waitStartUntil(t, ended)
	f.waitStartUntil(t, ended)
	cancel()
	r := wait(t, ch)
	if r.err != nil || r.res.Status != store.GoalBlocked || r.res.Reason != "interrupted: run `mill run "+g+"` to continue" {
		t.Fatalf("RunGoal = %+v", r)
	}
	if slices.Contains(f.events, "start "+c) || slices.Contains(f.events, "start "+d) {
		t.Fatalf("started after cancel: %v", f.events)
	}
	// Both running tasks returned before RunGoal did.
	if !slices.Contains(f.events, "end "+a) || !slices.Contains(f.events, "end "+b) {
		t.Fatalf("did not wait for running tasks: %v", f.events)
	}
	for _, id := range []string{a, b, c, d} {
		if got := status(t, s, id); got.Status != store.TaskPending {
			t.Errorf("%s = %+v, want pending", id, got)
		}
	}
	gl, _ := s.GetGoal(context.Background(), g)
	if gl.Status != store.GoalBlocked || gl.Reason != r.res.Reason {
		t.Fatalf("goal = %+v", gl)
	}
}

func TestRetryBlockedRequeuesBlockedAndFailedTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c", deps: []string{"a", "b"}})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	if err := s.SetTaskStatus(ctx, a, store.TaskBlocked, store.PhaseGate, "gate failed"); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, b, store.TaskFailed)
	if err := s.SetTaskStatus(ctx, b, store.TaskFailed, "", "mill error: x"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetGoalStatus(ctx, g, store.GoalBlocked, "a blocked"); err != nil {
		t.Fatal(err)
	}
	f := newFake(s)
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Sleep: pollSleep}

	// Without the option nothing can start and the goal stays blocked.
	res, err := sch.RunGoal(ctx, g, Options{})
	if err != nil || res.Status != store.GoalBlocked || len(f.events) != 0 {
		t.Fatalf("plain run = %+v, %v, events %v", res, err, f.events)
	}

	res, err = sch.RunGoal(ctx, g, Options{RetryBlocked: true})
	if err != nil || res.Status != store.GoalDone {
		t.Fatalf("retry run = %+v, %v", res, err)
	}
	for _, want := range []string{a + "=pending", b + "=pending", c + "=pending"} {
		if !slices.Contains(f.seen, want) {
			t.Errorf("RunTask did not see %s: %v", want, f.seen)
		}
	}
	evs, err := s.TaskEvents(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range evs {
		found = found || strings.Contains(string(e.Data), "retry requested")
	}
	if !found {
		t.Fatalf("no retry requested event for a: %+v", evs)
	}
}

func TestTaskLeftPendingIsStartedOnceAndReportedStuck(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c", deps: []string{"a"}})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	f := newFake(s)
	var mu sync.Mutex
	calls := map[string]int{}
	run := func(ctx context.Context, id string) (pipeline.Outcome, error) {
		if id == a {
			mu.Lock()
			calls[id]++
			mu.Unlock()
			return pipeline.Outcome{}, nil // returns without leaving pending
		}
		return f.run(ctx, id)
	}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: run, Sleep: pollSleep}
	ch := runAsync(context.Background(), sch, g, Options{})
	r := wait(t, ch)
	if r.err != nil || r.res.Status != store.GoalBlocked {
		t.Fatalf("RunGoal = %+v, %v", r.res, r.err)
	}
	mu.Lock()
	n := calls[a]
	mu.Unlock()
	if n != 1 {
		t.Errorf("RunTask called %d times for %s, want 1", n, a)
	}
	if !strings.Contains(r.res.Reason, a+" stuck") {
		t.Errorf("reason %q does not name %s as stuck", r.res.Reason, a)
	}
	if got := status(t, s, b).Status; got != store.TaskVerified {
		t.Errorf("%s = %s, want verified", b, got)
	}
	if got := status(t, s, c).Status; got != store.TaskPending {
		t.Errorf("%s = %s, want pending", c, got)
	}
}

func TestPublishedDependencyUnblocksDependent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	storetest.SetStatus(t, s, a, store.TaskPublished)
	f := newFake(s)
	res, err := (&Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Sleep: pollSleep}).RunGoal(ctx, g, Options{})
	if err != nil || res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v", res, err)
	}
	if f.index("start "+a) >= 0 || f.index("start "+b) < 0 {
		t.Fatalf("events = %v, want only b to run", f.events)
	}
	if got := status(t, s, a).Status; got != store.TaskPublished {
		t.Fatalf("a = %s, want published", got)
	}
}

func TestGoalOfPublishedAndLandedTasksIsDone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	storetest.SetStatus(t, s, store.TaskID(g, "a"), store.TaskPublished)
	storetest.SetStatus(t, s, store.TaskID(g, "b"), store.TaskLanded)
	f := newFake(s)
	res, err := (&Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Sleep: pollSleep}).RunGoal(ctx, g, Options{})
	if err != nil || res.Status != store.GoalDone || res.Reason != "" {
		t.Fatalf("RunGoal = %+v, %v", res, err)
	}
	if len(f.events) != 0 {
		t.Fatalf("ran tasks: %v", f.events)
	}
}

// A blocked goal's reason does not list published or landed tasks as stopped or needed.
func TestBlockedReasonTreatsPublishedAndLandedAsFinished(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "l"}, task{id: "x"}, task{id: "b", deps: []string{"a", "l", "x"}})
	a, l, x, b := store.TaskID(g, "a"), store.TaskID(g, "l"), store.TaskID(g, "x"), store.TaskID(g, "b")
	storetest.SetStatus(t, s, a, store.TaskPublished)
	storetest.SetStatus(t, s, l, store.TaskLanded)
	f := newFake(s)
	f.decide = func(string) (string, string, error) { return store.TaskBlocked, "nope", nil }
	res, err := (&Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Sleep: pollSleep}).RunGoal(ctx, g, Options{})
	if err != nil || res.Status != store.GoalBlocked {
		t.Fatalf("RunGoal = %+v, %v", res, err)
	}
	if want := x + " blocked (nope); waiting: " + b + " (needs " + x + ")"; res.Reason != want {
		t.Fatalf("reason = %q, want %q", res.Reason, want)
	}
}

func TestRateLimitStopsNewStartsLetsRunningFinishAndBlocksGoal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c"})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	f := newFake(s, b)
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.Local)
	f.limits[a] = time.Date(2026, 11, 22, 12, 50, 0, 0, time.Local)
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Now: func() time.Time { return now }, Sleep: pollSleep}
	ch, ended := swsRunGoal(ctx, sch, g, Options{})
	f.waitStartUntil(t, ended)
	f.waitStartUntil(t, ended)
	// a ended rate limited at once; b is still running and must be allowed to finish. The
	// scheduler releases a's claim when it takes a's result: releasing b before that could
	// deliver b's result first, and c would rightly start.
	testenv.EventuallyUntil(t, "the scheduler to take a's result", func() bool {
		claims, err := s.ClaimedTasks(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, held := claims[a]
		return !held
	}, ended)
	f.release[b] <- store.TaskVerified
	r := wait(t, ch)
	want := "rate limited: " + a + " hit the account's usage limit; resets at 12:50; run `mill run " + g + " --retry-blocked` after that"
	if r.err != nil || r.res.Status != store.GoalBlocked || r.res.Reason != want {
		t.Fatalf("RunGoal = %+v, want reason %q", r, want)
	}
	if f.index("start "+c) >= 0 {
		t.Fatalf("c started after the rate limit: %v", f.events)
	}
	if got := status(t, s, b); got.Status != store.TaskVerified {
		t.Fatalf("b = %+v, want verified", got)
	}
	if got := status(t, s, a); got.Status != store.TaskBlocked || !strings.HasPrefix(got.Reason, "rate limited:") {
		t.Fatalf("a = %+v", got)
	}
	gl, _ := s.GetGoal(ctx, g)
	if gl.Status != store.GoalBlocked || gl.Reason != want {
		t.Fatalf("goal = %+v", gl)
	}

	res, err := sch.RunGoal(ctx, g, Options{RetryBlocked: true})
	if err != nil || res.Status != store.GoalDone {
		t.Fatalf("retry run = %+v, %v", res, err)
	}
	if !slices.Contains(f.seen, a+"=pending") || !slices.Contains(f.seen, c+"=pending") {
		t.Fatalf("retry did not run a and c from pending: %v", f.seen)
	}
}

func TestWaitOnLimitSleepsUntilResetThenFinishesGoal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s)
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.Local)
	f.limits[a] = time.Date(2026, 11, 22, 12, 50, 0, 0, time.Local)
	clock := &limitWaitClock{now: now}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Out: out,
		Now: clock.Now,
		Sleep: func(ctx context.Context, d time.Duration) error {
			if f.index("start "+b) >= 0 {
				t.Errorf("b started before the wait")
			}
			return clock.Sleep(ctx, d)
		}}
	res, err := sch.RunGoal(ctx, g, Options{WaitOnLimit: true})
	if err != nil || res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", res, err, out)
	}
	slept := clock.sleeps()
	if want := 2*time.Hour + 51*time.Minute; limitWaitSum(slept) != want || !clock.Now().Equal(now.Add(want)) {
		t.Fatalf("slept %d slices totalling %v, want %v", len(slept), limitWaitSum(slept), want)
	}
	for _, d := range slept {
		if d > DefaultLimitPollInterval {
			t.Fatalf("slice %v longer than the default %v", d, DefaultLimitPollInterval)
		}
	}
	if !strings.Contains(out.String(), "waiting until 12:51 to resume") {
		t.Fatalf("output:\n%s", out)
	}
	if !slices.Equal(f.seen, []string{a + "=pending", a + "=pending", b + "=pending"}) &&
		!slices.Equal(f.seen, []string{a + "=pending", b + "=pending", a + "=pending"}) {
		t.Fatalf("seen = %v", f.seen)
	}
	for _, id := range []string{a, b} {
		if got := status(t, s, id); got.Status != store.TaskVerified {
			t.Errorf("%s = %+v", id, got)
		}
	}
}

func TestWaitOnLimitWaitsFifteenMinutesWhenResetUnknown(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"})
	f := newFake(s)
	f.limits[store.TaskID(g, "a")] = time.Time{}
	clock := &limitWaitClock{now: time.Date(2026, 11, 22, 10, 0, 0, 0, time.Local)}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Now: clock.Now, Sleep: clock.Sleep}
	res, err := sch.RunGoal(context.Background(), g, Options{WaitOnLimit: true})
	if err != nil || res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v", res, err)
	}
	if got := limitWaitSum(clock.sleeps()); got != 15*time.Minute {
		t.Fatalf("slept %v in total, want 15m", got)
	}
}

func TestCancelDuringLimitWaitLeavesGoalInterrupted(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s)
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.Local)
	f.limits[a] = now.Add(time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Now: func() time.Time { return now },
		Sleep: func(ctx context.Context, d time.Duration) error {
			cancel()
			<-ctx.Done()
			return ctx.Err()
		}}
	res, err := sch.RunGoal(ctx, g, Options{WaitOnLimit: true})
	if err != nil || res.Status != store.GoalBlocked || res.Reason != InterruptedReason(g) {
		t.Fatalf("RunGoal = %+v, %v", res, err)
	}
	if f.index("start "+b) >= 0 || len(f.seen) != 1 {
		t.Fatalf("tasks ran after the cancel: %v", f.events)
	}
	for _, id := range []string{a, b} {
		if got := status(t, s, id); got.Status != store.TaskPending {
			t.Errorf("%s = %+v, want pending", id, got)
		}
	}
	gl, _ := s.GetGoal(context.Background(), g)
	if gl.Status != store.GoalBlocked || gl.Reason != InterruptedReason(g) {
		t.Fatalf("goal = %+v", gl)
	}
}

func TestDoneGoalWithUnfinishedTaskRunsAsApproved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := g+"/a", g+"/b"
	storetest.SetStatus(t, s, a, store.TaskVerified)
	if err := s.SetGoalStatus(ctx, g, store.GoalDone, ""); err != nil {
		t.Fatal(err)
	}
	f := newFake(s)
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Sleep: pollSleep}
	res, err := sch.RunGoal(ctx, g, Options{})
	if err != nil || res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v", res, err)
	}
	if got := status(t, s, b).Status; got != store.TaskVerified {
		t.Errorf("%s = %s", b, got)
	}
	if len(f.events) != 2 || f.events[0] != "start "+b {
		t.Errorf("events = %v, want only %s to run", f.events, b)
	}
}
