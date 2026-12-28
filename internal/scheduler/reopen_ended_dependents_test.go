package scheduler

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// reopenEndedMoveHead adds a commit to branch (task id's) and records it as the task's head
// in the store, as a re-run of the task would. It returns the new head.
func reopenEndedMoveHead(t *testing.T, r *repo, s *store.Store, id, branch, file string) string {
	t.Helper()
	head := r.commit(branch, file)
	r.git("checkout", "-q", "main")
	br, err := s.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	br.HeadSHA = head
	if err := s.SaveBranch(context.Background(), br); err != nil {
		t.Fatal(err)
	}
	return head
}

// reopenEndedContains reports whether branch contains commit sha.
func reopenEndedContains(t *testing.T, r *repo, sha, branch string) bool {
	t.Helper()
	ok, err := gitx.IsAncestor(context.Background(), r.dir, sha, branch)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestReopenEndedBlockedDependentIsRequeuedOntoDependencyNewHead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	r := newRepo(t)
	r.branch(s, a, "mill/a", r.git("rev-parse", "main"))
	r.branch(s, b, "mill/b", r.git("rev-parse", "mill/a"))
	setStatuses(t, s, store.TaskVerified, a)

	f := newFake(s)
	m := &merger{dir: r.dir, branches: map[string][2]string{b: {"mill/b", "mill/a"}}}
	const baseReason = "the gate fails on the starting point too"
	var (
		mu         sync.Mutex
		newHead    string
		bRuns      int
		hadNewHead []bool
	)
	run := func(ctx context.Context, id string) (pipeline.Outcome, error) {
		if id != b {
			return f.run(ctx, id)
		}
		mu.Lock()
		bRuns++
		n := bRuns
		if n > 1 {
			hadNewHead = append(hadNewHead, reopenEndedContains(t, r, newHead, "mill/b"))
		}
		mu.Unlock()
		if n > 1 {
			return f.run(ctx, id)
		}
		// While b runs, a is reopened and verified again elsewhere with a new head; b's gate
		// then fails on a's old head, which b still sits on.
		bg := context.WithoutCancel(ctx)
		if err := s.SetTaskStatus(bg, id, store.TaskRunning, store.PhaseImplement, ""); err != nil {
			return pipeline.Outcome{}, err
		}
		mu.Lock()
		newHead = reopenEndedMoveHead(t, r, s, a, "mill/a", "a2.txt")
		mu.Unlock()
		if err := s.SetTaskStatus(bg, id, store.TaskBlocked, store.PhaseGate, baseReason); err != nil {
			return pipeline.Outcome{}, err
		}
		return pipeline.Outcome{Status: store.TaskBlocked, Reason: baseReason}, nil
	}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: run, Sleep: pollSleep, Out: out}
	res := wait(t, runAsync(ctx, sch, g, Options{Reprepare: m.reprepare, RepoDir: r.dir, BaseBranch: "main"}), out.String,
		func() string { return taskStates(s, a, b) })
	log := out.String()
	if res.err != nil || res.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", res.res, res.err, log)
	}
	if want := b + ": pending: requeued: dependency " + a + " was reopened"; !strings.Contains(log, want) {
		t.Errorf("log lacks %q:\n%s", want, log)
	}
	if got := requeuedEvents(t, s, b); !slices.Equal(got, []string{a}) {
		t.Errorf("%s task-requeued events name %v, want [%s]", b, got, a)
	}
	if got := m.called(); !slices.Equal(got, []string{b}) {
		t.Errorf("Reprepare called for %v, want [%s]", got, b)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(hadNewHead, []bool{true}) {
		t.Errorf("%s re-runs on %s's new head: %v, want [true]\n%s", b, a, hadNewHead, log)
	}
	if tk := status(t, s, b); tk.Status != store.TaskVerified || tk.Reason == baseReason {
		t.Errorf("%s = %s (%s), want verified", b, tk.Status, tk.Reason)
	}
}

func TestReopenEndedBlockedDependentWaitsForPendingDependency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	r := newRepo(t)
	r.branch(s, a, "mill/a", r.git("rev-parse", "main"))
	r.branch(s, b, "mill/b", r.git("rev-parse", "mill/a"))
	setStatuses(t, s, store.TaskVerified, a)

	f := newFake(s, a)
	m := &merger{dir: r.dir, branches: map[string][2]string{b: {"mill/b", "mill/a"}}}
	const baseReason = "the gate fails on the starting point too"
	var (
		mu         sync.Mutex
		bRuns      int
		depStatus  []string
		hadNewHead []bool
		newHead    string
	)
	run := func(ctx context.Context, id string) (pipeline.Outcome, error) {
		if id != b {
			return f.run(ctx, id)
		}
		mu.Lock()
		bRuns++
		n := bRuns
		if n > 1 {
			dt, err := s.GetTask(context.Background(), a)
			if err != nil {
				mu.Unlock()
				return pipeline.Outcome{}, err
			}
			depStatus = append(depStatus, dt.Status)
			hadNewHead = append(hadNewHead, reopenEndedContains(t, r, newHead, "mill/b"))
		}
		mu.Unlock()
		if n > 1 {
			return f.run(ctx, id)
		}
		// a is reopened while b runs, and b's gate fails on a's old head before the run looks.
		bg := context.WithoutCancel(ctx)
		if err := s.SetTaskStatus(bg, id, store.TaskRunning, store.PhaseImplement, ""); err != nil {
			return pipeline.Outcome{}, err
		}
		storetest.SetStatus(t, s, a, store.TaskPending)
		if err := s.SetTaskStatus(bg, id, store.TaskBlocked, store.PhaseGate, baseReason); err != nil {
			return pipeline.Outcome{}, err
		}
		return pipeline.Outcome{Status: store.TaskBlocked, Reason: baseReason}, nil
	}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: run, Sleep: pollSleep, Out: out}
	ch, ended := swsRunGoal(ctx, sch, g, Options{Reprepare: m.reprepare, RepoDir: r.dir, BaseBranch: "main"})

	if id := f.waitStartUntil(t, ended); id != a {
		t.Fatalf("start = %s, want %s", id, a)
	}
	// a is held running: b waits for it, pending and not blocked.
	tk := waitTaskStatus(t, s, b, store.TaskPending, ended)
	if want := "requeued: dependency " + a + " was reopened"; tk.Reason != want {
		t.Errorf("%s reason = %q, want %q\n%s", b, tk.Reason, want, out.String())
	}
	mu.Lock()
	newHead = reopenEndedMoveHead(t, r, s, a, "mill/a", "a2.txt")
	mu.Unlock()
	f.release[a] <- store.TaskVerified

	res := wait(t, ch, out.String, func() string { return taskStates(s, a, b) })
	log := out.String()
	if res.err != nil || res.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", res.res, res.err, log)
	}
	if got := requeuedEvents(t, s, b); !slices.Equal(got, []string{a}) {
		t.Errorf("%s task-requeued events name %v, want [%s]", b, got, a)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(depStatus, []string{store.TaskVerified}) || !slices.Equal(hadNewHead, []bool{true}) {
		t.Errorf("%s re-ran with %s %v, on its new head %v; want [verified], [true]\n%s", b, a, depStatus, hadNewHead, log)
	}
	if tk := status(t, s, b); tk.Status != store.TaskVerified {
		t.Errorf("%s = %s (%s), want verified", b, tk.Status, tk.Reason)
	}
}

func TestReopenEndedVerifiedDependentIsResetAndRerun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}}, task{id: "c"})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	r := newRepo(t)
	r.branch(s, a, "mill/a", r.git("rev-parse", "main"))
	r.branch(s, b, "mill/b", r.git("rev-parse", "mill/a"))
	setStatuses(t, s, store.TaskVerified, a, b)

	// c keeps the run going while a is reopened.
	f := newFake(s, a, c)
	m := &merger{dir: r.dir, branches: map[string][2]string{b: {"mill/b", "mill/a"}}}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Sleep: pollSleep, Out: out}
	ch, ended := swsRunGoal(ctx, sch, g, Options{Reprepare: m.reprepare, RepoDir: r.dir, BaseBranch: "main"})

	if id := f.waitStartUntil(t, ended); id != c {
		t.Fatalf("first start = %s, want %s", id, c)
	}
	newHead := reopenEndedMoveHead(t, r, s, a, "mill/a", "a2.txt")
	storetest.SetStatus(t, s, a, store.TaskPending)
	tk := waitTaskStatus(t, s, b, store.TaskPending, ended)
	if want := "requeued: dependency " + a + " was reopened"; tk.Reason != want {
		t.Errorf("%s reason = %q, want %q\n%s", b, tk.Reason, want, out.String())
	}
	if id := f.waitStartUntil(t, ended); id != a {
		t.Fatalf("second start = %s, want %s", id, a)
	}
	f.release[a] <- store.TaskVerified
	if id := f.waitStartUntil(t, ended); id != b {
		t.Fatalf("third start = %s, want %s", id, b)
	}
	waitTaskStatus(t, s, b, store.TaskVerified, ended)
	f.release[c] <- store.TaskVerified

	res := wait(t, ch, out.String, func() string { return taskStates(s, a, b, c) })
	log := out.String()
	if res.err != nil || res.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", res.res, res.err, log)
	}
	if got := requeuedEvents(t, s, b); !slices.Equal(got, []string{a}) {
		t.Errorf("%s task-requeued events name %v, want [%s]", b, got, a)
	}
	if got := m.called(); !slices.Equal(got, []string{b}) {
		t.Errorf("Reprepare called for %v, want [%s]", got, b)
	}
	if !reopenEndedContains(t, r, newHead, "mill/b") {
		t.Errorf("%s's branch lacks %s's new head %s", b, a, newHead)
	}
	if n := strings.Count(log, b+": started"); n != 1 {
		t.Errorf("%s started %d times, want 1\n%s", b, n, log)
	}
}

func TestReopenEndedLeavesPublishedDependentUntouched(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}}, task{id: "c"})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	r := newRepo(t)
	r.branch(s, a, "mill/a", r.git("rev-parse", "main"))
	r.branch(s, b, "mill/b", r.git("rev-parse", "mill/a"))
	setStatuses(t, s, store.TaskVerified, a)
	setStatuses(t, s, store.TaskPublished, b)

	f := newFake(s, a, c)
	rc := &recorder{}
	cs := &countingSleep{}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 3, RunTask: f.run, Sleep: cs.sleep, Out: out}
	ch, ended := swsRunGoal(ctx, sch, g, Options{Reprepare: rc.reprepare, RepoDir: r.dir, BaseBranch: "main"})

	if id := f.waitStartUntil(t, ended); id != c {
		t.Fatalf("first start = %s, want %s", id, c)
	}
	reopenEndedMoveHead(t, r, s, a, "mill/a", "a2.txt")
	storetest.SetStatus(t, s, a, store.TaskPending)
	if id := f.waitStartUntil(t, ended); id != a {
		t.Fatalf("second start = %s, want %s", id, a)
	}
	cs.waitPolls(t, 5, ended)
	if got := status(t, s, b).Status; got != store.TaskPublished {
		t.Fatalf("%s = %s while %s was reopened, want published\n%s", b, got, a, out.String())
	}
	f.release[a] <- store.TaskVerified
	f.release[c] <- store.TaskVerified

	res := wait(t, ch, out.String, func() string { return taskStates(s, a, b, c) })
	log := out.String()
	if res.err != nil || res.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", res.res, res.err, log)
	}
	if got := status(t, s, b).Status; got != store.TaskPublished {
		t.Errorf("%s = %s, want published", b, got)
	}
	if strings.Contains(log, b+": started") || strings.Contains(log, "requeued") {
		t.Errorf("%s was requeued or restarted:\n%s", b, log)
	}
	if got := requeuedEvents(t, s, b); len(got) != 0 {
		t.Errorf("%s has task-requeued events %v, want none", b, got)
	}
	if got := rc.called(); len(got) != 0 {
		t.Errorf("Reprepare called for %v, want none", got)
	}
}
