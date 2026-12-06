package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// merger is a Reprepare callback that moves a task's branch onto its dependency's branch by
// merging it, and records the tasks it is called for.
type merger struct {
	dir      string
	branches map[string][2]string // task id -> {its branch, its dependency's branch}

	mu  sync.Mutex
	ids []string
}

func (m *merger) reprepare(ctx context.Context, t store.Task) error {
	m.mu.Lock()
	m.ids = append(m.ids, t.ID)
	m.mu.Unlock()
	b, ok := m.branches[t.ID]
	if !ok {
		return fmt.Errorf("no branches known for %s", t.ID)
	}
	ident := []string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}
	for _, args := range [][]string{
		{"checkout", "-q", b[0]},
		{"merge", "-q", "--no-edit", b[1]},
		{"checkout", "-q", "main"},
	} {
		if _, err := gitx.Run(ctx, m.dir, append(ident, args...)...); err != nil {
			return err
		}
	}
	return nil
}

func (m *merger) called() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.ids)
}

// requeuedEvents returns the dependency of each task-requeued event of id.
func requeuedEvents(t *testing.T, s *store.Store, id string) []string {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var deps []string
	for _, ev := range evs {
		if ev.Kind != EventTaskRequeued {
			continue
		}
		var d struct {
			Dependency string `json:"dependency"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatalf("task-requeued event %d of %s: %v", ev.Seq, id, err)
		}
		deps = append(deps, d.Dependency)
	}
	return deps
}

// countingSleep is pollSleep that counts its calls, so a test can wait for the run loop to
// have polled a number of times.
type countingSleep struct{ n atomic.Int64 }

func (c *countingSleep) sleep(ctx context.Context, d time.Duration) error {
	c.n.Add(1)
	return pollSleep(ctx, d)
}

// waitPolls waits until the run loop has slept at least n more times than when called.
func (c *countingSleep) waitPolls(t *testing.T, n int64) {
	t.Helper()
	want := c.n.Load() + n
	deadline := time.Now().Add(hangGuard)
	for c.n.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("the run loop polled %d times, want %d", c.n.Load(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestReopenedDependencyInterruptsAndRequeuesRunningDependent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	r := newRepo(t)
	r.branch(s, a, "mill/a", r.git("rev-parse", "main"))
	r.branch(s, b, "mill/b", r.git("rev-parse", "mill/a"))
	setStatuses(t, s, store.TaskVerified, a)

	f := newFake(s, a, b)
	m := &merger{dir: r.dir, branches: map[string][2]string{b: {"mill/b", "mill/a"}}}
	type restart struct {
		depStatus  string
		hasNewHead bool
	}
	var (
		mu       sync.Mutex
		newHead  string
		restarts []restart
		bStarts  int
	)
	run := func(ctx context.Context, id string) (pipeline.Outcome, error) {
		if id == b {
			mu.Lock()
			bStarts++
			if bStarts > 1 {
				dt, err := s.GetTask(context.Background(), a)
				if err != nil {
					mu.Unlock()
					return pipeline.Outcome{}, err
				}
				ok, err := gitx.IsAncestor(context.Background(), r.dir, newHead, "mill/b")
				if err != nil {
					mu.Unlock()
					return pipeline.Outcome{}, err
				}
				restarts = append(restarts, restart{dt.Status, ok})
			}
			mu.Unlock()
		}
		return f.run(ctx, id)
	}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: run, Sleep: pollSleep, Out: out}
	ch := runAsync(ctx, sch, g, Options{Reprepare: m.reprepare, RepoDir: r.dir, BaseBranch: "main"})

	if id := f.waitStart(t); id != b {
		t.Fatalf("first start = %s, want %s", id, b)
	}
	// a is sent back (as a merge-check reopen or `mill review changes` would) while b runs.
	storetest.SetStatus(t, s, a, store.TaskPending)
	if id := f.waitStart(t); id != a {
		t.Fatalf("second start = %s, want %s", id, a)
	}
	// a is held running: b has been cancelled and must wait for a, pending and not blocked.
	tk := waitTaskStatus(t, s, b, store.TaskPending)
	if want := "requeued: dependency " + a + " was reopened"; tk.Reason != want {
		t.Errorf("%s reason = %q, want %q\n%s", b, tk.Reason, want, out.String())
	}
	if got := requeuedEvents(t, s, b); !slices.Equal(got, []string{a}) {
		t.Errorf("%s task-requeued events name %v, want [%s]", b, got, a)
	}

	mu.Lock()
	newHead = r.commit("mill/a", "a2.txt")
	r.git("checkout", "-q", "main")
	mu.Unlock()
	f.release[a] <- store.TaskVerified
	if id := f.waitStart(t); id != b {
		t.Fatalf("third start = %s, want %s", id, b)
	}
	f.release[b] <- store.TaskVerified

	res := wait(t, ch, out.String, func() string { return taskStates(s, a, b) })
	log := out.String()
	if res.err != nil || res.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", res.res, res.err, log)
	}
	if !strings.Contains(log, b+": interrupted: dependency "+a+" was reopened; restarting it on its new head") {
		t.Errorf("log lacks the interrupt line:\n%s", log)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(restarts) != 1 {
		t.Fatalf("%s restarted %d times, want 1\n%s", b, len(restarts), log)
	}
	if restarts[0].depStatus != store.TaskVerified {
		t.Errorf("%s restarted while %s was %s, want verified", b, a, restarts[0].depStatus)
	}
	if !restarts[0].hasNewHead {
		t.Errorf("%s restarted on a branch without %s's new head %s", b, a, newHead)
	}
	if got := m.called(); !slices.Equal(got, []string{b}) {
		t.Errorf("Reprepare called for %v, want [%s]", got, b)
	}
	if got := status(t, s, b).Status; got != store.TaskVerified {
		t.Errorf("%s = %s, want verified", b, got)
	}
}

func TestReopenedDependencyLeavesDependentsOfOtherTasksRunning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "x"}, task{id: "b", deps: []string{"a"}})
	a, x, b := store.TaskID(g, "a"), store.TaskID(g, "x"), store.TaskID(g, "b")
	setStatuses(t, s, store.TaskVerified, a, x)

	f := newFake(s, b)
	cs := &countingSleep{}
	out := &syncBuf{}
	rc := &recorder{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Sleep: cs.sleep, Out: out}
	ch := runAsync(ctx, sch, g, Options{Reprepare: rc.reprepare, RepoDir: t.TempDir(), BaseBranch: "main"})

	if id := f.waitStart(t); id != b {
		t.Fatalf("first start = %s, want %s", id, b)
	}
	// x is no dependency of b: reopening it reruns x but leaves b running.
	storetest.SetStatus(t, s, x, store.TaskPending)
	if id := f.waitStart(t); id != x {
		t.Fatalf("second start = %s, want %s", id, x)
	}
	waitTaskStatus(t, s, x, store.TaskVerified)
	cs.waitPolls(t, 5)
	if got := status(t, s, b).Status; got != store.TaskRunning {
		t.Fatalf("%s = %s while its dependency stayed verified, want running\n%s", b, got, out.String())
	}
	f.release[b] <- store.TaskVerified

	res := wait(t, ch, out.String, func() string { return taskStates(s, a, x, b) })
	log := out.String()
	if res.err != nil || res.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", res.res, res.err, log)
	}
	if n := strings.Count(log, b+": started"); n != 1 {
		t.Errorf("%s started %d times, want 1\n%s", b, n, log)
	}
	if strings.Contains(log, "interrupted") || strings.Contains(log, "requeued") {
		t.Errorf("a task was interrupted:\n%s", log)
	}
	if got := requeuedEvents(t, s, b); len(got) != 0 {
		t.Errorf("%s has task-requeued events %v, want none", b, got)
	}
	if got := rc.called(); len(got) != 0 {
		t.Errorf("Reprepare called for %v, want none", got)
	}
}

func TestReopenedDependencyLeavesCtrlCBlockingRunningTasksAsInterrupted(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	setStatuses(t, s, store.TaskVerified, a)

	f := newFake(s, b)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Sleep: pollSleep, Out: out}
	ch := runAsync(ctx, sch, g, Options{})
	if id := f.waitStart(t); id != b {
		t.Fatalf("first start = %s, want %s", id, b)
	}
	cancel()

	res := wait(t, ch, out.String, func() string { return taskStates(s, a, b) })
	log := out.String()
	if res.err != nil || res.res.Status != store.GoalBlocked || res.res.Reason != InterruptedReason(g) {
		t.Fatalf("RunGoal = %+v, %v\n%s", res.res, res.err, log)
	}
	// b's run ended blocked as interrupted, then the run put it back to pending as before.
	interrupted := nthStatusEventSeq(t, s, b, func(st string) bool { return st == store.TaskBlocked }, 1)
	if interrupted == 0 {
		t.Errorf("%s was never blocked as interrupted\n%s", b, log)
	}
	if tk := status(t, s, b); tk.Status != store.TaskPending || tk.Reason != ReasonInterrupted {
		t.Errorf("%s = %s (%s), want pending (%s)", b, tk.Status, tk.Reason, ReasonInterrupted)
	}
	if got := requeuedEvents(t, s, b); len(got) != 0 {
		t.Errorf("%s has task-requeued events %v, want none", b, got)
	}
	if strings.Contains(log, "requeued") || strings.Contains(log, "was reopened") {
		t.Errorf("Ctrl-C was reported as a reopened dependency:\n%s", log)
	}
}
