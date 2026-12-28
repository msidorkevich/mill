package scheduler

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/testenv"
)

// ctxWatch wraps a fake's run and records, for each run of a task, whether its context was
// cancelled when the run returned.
type ctxWatch struct {
	f *fake

	mu        sync.Mutex
	cancelled map[string][]bool
}

func (w *ctxWatch) run(ctx context.Context, id string) (pipeline.Outcome, error) {
	out, err := w.f.run(ctx, id)
	w.mu.Lock()
	w.cancelled[id] = append(w.cancelled[id], ctx.Err() != nil)
	w.mu.Unlock()
	return out, err
}

func (w *ctxWatch) runs(id string) []bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.cancelled[id])
}

// reopenWhileRunning starts b, reopens and redoes its dependency a while b is held running,
// and lets a end verified again at a new head, which it returns. b is still held on return.
// ended is the End of the run.
func reopenWhileRunning(t *testing.T, s *store.Store, r *repo, f *fake, cs *countingSleep, out *syncBuf, a, b string, ended testenv.End) string {
	t.Helper()
	if id := f.waitStartUntil(t, ended); id != b {
		t.Fatalf("first start = %s, want %s", id, b)
	}
	// a is sent back (as a CI fix or a redo does) while b runs.
	storetest.SetStatus(t, s, a, store.TaskPending)
	if id := f.waitStartUntil(t, ended); id != a {
		t.Fatalf("second start = %s, want %s", id, a)
	}
	newA := newParentHead(t, r, s, a)
	f.release[a] <- store.TaskVerified
	waitTaskStatus(t, s, a, store.TaskVerified, ended)
	// The run has seen a pending, running and verified again while b ran on.
	cs.waitPolls(t, 3, ended)
	if got := status(t, s, b).Status; got != store.TaskRunning {
		t.Fatalf("%s = %s after %s was reopened and verified again, want running\n%s", b, got, a, out.String())
	}
	return newA
}

func TestRunningDependentNotInterruptedAndFollowedWhenVerified(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	r := newRepo(t)
	r.branch(s, a, "mill/a", r.git("rev-parse", "main"))
	oldA := r.git("rev-parse", "mill/a")
	r.branch(s, b, "mill/b", oldA)
	setStatuses(t, s, store.TaskVerified, a)

	f := newFake(s, a, b)
	w := &ctxWatch{f: f, cancelled: map[string][]bool{}}
	fl := newFollower(s, r.dir, map[string]string{b: a})
	cs := &countingSleep{}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: w.run, FollowTask: fl.follow, Sleep: cs.sleep, Out: out}
	ch, ended := swsRunGoal(ctx, sch, g, Options{RepoDir: r.dir, BaseBranch: "main"})

	newA := reopenWhileRunning(t, s, r, f, cs, out, a, b, ended)
	if got := fl.log(); len(got) != 0 {
		t.Fatalf("%s was followed while it was running: %v\n%s", b, got, out.String())
	}
	f.release[b] <- store.TaskVerified

	res := wait(t, ch, out.String, func() string { return taskStates(s, a, b) })
	log := out.String()
	if res.err != nil || res.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", res.res, res.err, log)
	}
	if got := w.runs(b); !slices.Equal(got, []bool{false}) {
		t.Errorf("%s runs ended with their context cancelled = %v, want [false]\n%s", b, got, log)
	}
	if strings.Contains(log, "interrupted: dependency") {
		t.Errorf("%s was interrupted:\n%s", b, log)
	}
	if got, want := fl.log(), []string{"start " + b, "moved " + b, "gated " + b, "verified " + b, "end " + b}; !slices.Equal(got, want) {
		t.Errorf("follow steps = %v, want %v\n%s", got, want, log)
	}
	if n := f.starts(b); n != 1 {
		t.Errorf("%s got %d implementer runs, want 1\n%s", b, n, log)
	}
	if got := status(t, s, b).Status; got != store.TaskVerified {
		t.Errorf("%s = %s, want verified", b, got)
	}
	if !contains(t, r, newA, "mill/b") || contains(t, r, oldA, "mill/b") {
		t.Errorf("mill/b is not on %s's new head %s alone\n%s", a, newA, log)
	}
	if got := requeuedEvents(t, s, b); len(got) != 0 {
		t.Errorf("%s has task-requeued events %v, want none", b, got)
	}
}

func TestRunningDependentNotInterruptedAndRepreparedWhenFailed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	r := newRepo(t)
	r.branch(s, a, "mill/a", r.git("rev-parse", "main"))
	r.branch(s, b, "mill/b", r.git("rev-parse", "mill/a"))
	setStatuses(t, s, store.TaskVerified, a)

	f := newFake(s, a, b)
	w := &ctxWatch{f: f, cancelled: map[string][]bool{}}
	m := &merger{dir: r.dir, branches: map[string][2]string{b: {"mill/b", "mill/a"}}}
	var (
		mu         sync.Mutex
		newA       string
		hadNewHead []bool
	)
	run := func(ctx context.Context, id string) (pipeline.Outcome, error) {
		if id == b {
			mu.Lock()
			if newA != "" {
				hadNewHead = append(hadNewHead, contains(t, r, newA, "mill/b"))
			}
			mu.Unlock()
		}
		return w.run(ctx, id)
	}
	cs := &countingSleep{}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: run, Sleep: cs.sleep, Out: out}
	ch, ended := swsRunGoal(ctx, sch, g, Options{Reprepare: m.reprepare, RepoDir: r.dir, BaseBranch: "main"})

	head := reopenWhileRunning(t, s, r, f, cs, out, a, b, ended)
	mu.Lock()
	newA = head
	mu.Unlock()
	f.release[b] <- store.TaskFailed
	if id := f.waitStartUntil(t, ended); id != b {
		t.Fatalf("third start = %s, want %s", id, b)
	}
	f.release[b] <- store.TaskVerified

	res := wait(t, ch, out.String, func() string { return taskStates(s, a, b) })
	log := out.String()
	if res.err != nil || res.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", res.res, res.err, log)
	}
	if got := w.runs(b); !slices.Equal(got, []bool{false, false}) {
		t.Errorf("%s runs ended with their context cancelled = %v, want [false false]\n%s", b, got, log)
	}
	if strings.Contains(log, "interrupted: dependency") {
		t.Errorf("%s was interrupted:\n%s", b, log)
	}
	if got := m.called(); !slices.Equal(got, []string{b}) {
		t.Errorf("Reprepare called for %v, want [%s]", got, b)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(hadNewHead, []bool{true}) {
		t.Errorf("%s's next attempt ran on %s's new head: %v, want [true]\n%s", b, a, hadNewHead, log)
	}
	if got := requeuedEvents(t, s, b); !slices.Equal(got, []string{a}) {
		t.Errorf("%s task-requeued events name %v, want [%s]", b, got, a)
	}
	if got := status(t, s, b).Status; got != store.TaskVerified {
		t.Errorf("%s = %s, want verified", b, got)
	}
}
