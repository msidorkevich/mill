package scheduler

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

// addAutoApprovedFix drafts a goal with one task fixing forTask, approves it and records the
// auto-approval, the way the flaky-fix auto-approval does.
func addAutoApprovedFix(t *testing.T, s *store.Store, forTask string, x task) string {
	t.Helper()
	ctx := context.Background()
	g, err := s.CreateGoal(ctx, "fix flaky", nil)
	if err != nil {
		t.Fatal(err)
	}
	p := plan.Plan{Goal: "fix flaky", Assumptions: []string{}, Tasks: []taskspec.Spec{specOf(x)}}
	if err := s.ApproveGoal(ctx, g.ID, p); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, "flaky-fix-auto-approved", g.ID, "", store.FlakyFixAutoApprovedData{ForTask: forTask}); err != nil {
		t.Fatal(err)
	}
	return g.ID
}

func runFlakyTake(t *testing.T, opts RunOptions, out *syncBuf, s *store.Store, f *fake) (chan runAllResult, testenv.End) {
	t.Helper()
	opts.PollInterval = time.Millisecond
	return swsRunAll(context.Background(), joinedScheduler(s, f, 2, out), opts)
}

func TestRunTakesFlakyFixGoalApprovedMidRun(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	g1 := addGoal(t, s, task{id: "a"})
	a := store.TaskID(g1, "a")
	f := newFake(s, a)
	out := &syncBuf{}
	ch, ended := runFlakyTake(t, RunOptions{Goal: g1}, out, s, f)
	if got := f.waitStartUntil(t, ended); got != a {
		t.Fatalf("first start = %s, want %s", got, a)
	}
	g2 := addAutoApprovedFix(t, s, a, task{id: "fix"})
	fix := store.TaskID(g2, "fix")
	if got := f.waitStartUntil(t, ended); got != fix {
		t.Fatalf("second start = %s, want %s", got, fix)
	}
	f.release[a] <- store.TaskVerified
	r := waitAll(t, ch)
	if got := status(t, s, fix).Status; got != store.TaskVerified {
		t.Errorf("fix task = %s, want verified", got)
	}
	want := "goal " + g2 + ": flaky-fix draft approved automatically for " + a + "; taken into this run\n"
	if !strings.Contains(out.String(), want) {
		t.Errorf("log = %q, want %q", out.String(), want)
	}
	if resultOf(r.res, g2).Status != store.GoalDone {
		t.Errorf("fix goal result = %+v, want done", resultOf(r.res, g2))
	}
}

func TestRunDoesNotTakeFlakyFixGoalOutsideScope(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	g1 := addGoal(t, s, task{id: "a"})
	g3 := addGoal(t, s, task{id: "o"})
	a, o := store.TaskID(g1, "a"), store.TaskID(g3, "o")
	f := newFake(s, a)
	out := &syncBuf{}
	ch, ended := runFlakyTake(t, RunOptions{Goal: g1}, out, s, f)
	f.waitStartUntil(t, ended)
	g2 := addAutoApprovedFix(t, s, o, task{id: "fix"})
	// An in-scope fix appended after the outside one proves the outside event was looked at.
	g4 := addAutoApprovedFix(t, s, a, task{id: "fix"})
	if got := f.waitStartUntil(t, ended); got != store.TaskID(g4, "fix") {
		t.Fatalf("second start = %s, want the in-scope fix", got)
	}
	f.release[a] <- store.TaskVerified
	waitAll(t, ch)
	if got := status(t, s, store.TaskID(g2, "fix")).Status; got != store.TaskPending {
		t.Errorf("out-of-scope fix = %s, want pending", got)
	}
	if strings.Contains(out.String(), "goal "+g2+":") {
		t.Errorf("log = %q, want no mention of %s", out.String(), g2)
	}
}

func TestRunLimitedToOneTaskTakesNoFlakyFixGoal(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	g1 := addGoal(t, s, task{id: "a"})
	a := store.TaskID(g1, "a")
	f := newFake(s, a)
	out := &syncBuf{}
	var sleeps atomic.Int64
	sch := joinedScheduler(s, f, 2, out)
	sch.Sleep = func(ctx context.Context, d time.Duration) error {
		sleeps.Add(1)
		return pollSleep(ctx, d)
	}
	ch, ended := swsRunAll(context.Background(), sch, RunOptions{Goal: g1, Task: a, PollInterval: time.Millisecond})
	f.waitStartUntil(t, ended)
	g2 := addAutoApprovedFix(t, s, a, task{id: "fix"})
	// Barrier: the run went through two more loop iterations after the approval.
	base := sleeps.Load()
	addedTaskAwait(t, "the run to poll again", func() bool { return sleeps.Load() >= base+2 }, ended)
	f.release[a] <- store.TaskVerified
	waitAll(t, ch)
	if got := status(t, s, store.TaskID(g2, "fix")).Status; got != store.TaskPending {
		t.Errorf("fix = %s, want pending", got)
	}
	if strings.Contains(out.String(), "taken into this run") {
		t.Errorf("log = %q, want no goal taken", out.String())
	}
}

func TestRunDoesNotTakeFlakyFixGoalApprovedBeforeIt(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	g1 := addGoal(t, s, task{id: "a"})
	a := store.TaskID(g1, "a")
	old := addAutoApprovedFix(t, s, a, task{id: "fix"})
	f := newFake(s, a)
	out := &syncBuf{}
	ch, ended := runFlakyTake(t, RunOptions{Goal: g1}, out, s, f)
	f.waitStartUntil(t, ended)
	// An in-scope fix approved during the run proves the earlier event was looked past.
	g2 := addAutoApprovedFix(t, s, a, task{id: "fix"})
	if got := f.waitStartUntil(t, ended); got != store.TaskID(g2, "fix") {
		t.Fatalf("second start = %s, want the fix approved during the run", got)
	}
	f.release[a] <- store.TaskVerified
	waitAll(t, ch)
	if got := status(t, s, store.TaskID(old, "fix")).Status; got != store.TaskPending {
		t.Errorf("fix approved before the run = %s, want pending", got)
	}
	if strings.Contains(out.String(), "goal "+old+":") {
		t.Errorf("log = %q, want no mention of %s", out.String(), old)
	}
}
