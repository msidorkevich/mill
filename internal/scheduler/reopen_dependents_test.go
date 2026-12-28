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
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/testenv"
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

// waitPolls waits until the run loop has slept at least n more times than when called,
// failing at once when end, the run, has ended first.
func (c *countingSleep) waitPolls(t *testing.T, n int64, end testenv.End) {
	t.Helper()
	want := c.n.Load() + n
	testenv.EventuallyUntil(t, fmt.Sprintf("the run loop to poll %d times", want), func() bool {
		return c.n.Load() >= want
	}, end)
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
	ch, ended := swsRunGoal(ctx, sch, g, Options{Reprepare: rc.reprepare, RepoDir: t.TempDir(), BaseBranch: "main"})

	if id := f.waitStartUntil(t, ended); id != b {
		t.Fatalf("first start = %s, want %s", id, b)
	}
	// x is no dependency of b: reopening it reruns x but leaves b running.
	storetest.SetStatus(t, s, x, store.TaskPending)
	if id := f.waitStartUntil(t, ended); id != x {
		t.Fatalf("second start = %s, want %s", id, x)
	}
	waitTaskStatus(t, s, x, store.TaskVerified, ended)
	cs.waitPolls(t, 5, ended)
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
	ch, ended := swsRunGoal(ctx, sch, g, Options{})
	if id := f.waitStartUntil(t, ended); id != b {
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
