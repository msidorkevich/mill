package scheduler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
)

// follower is a FollowTask that moves a task's own commits onto its dependency's branch with
// git rebase, then marks it gated and verified, recording each step and what its dependency
// was when the follow started. fail makes the follow of a task return an error; noop makes it
// report verified without moving the task.
type follower struct {
	s    *store.Store
	dir  string
	dep  map[string]string // task id -> the dependency it is moved onto
	fail map[string]bool
	noop map[string]bool

	mu     sync.Mutex
	events []string
	// depAtStart is, per task followed, its dependency's status when the follow started.
	depAtStart map[string]string
}

func newFollower(s *store.Store, dir string, dep map[string]string) *follower {
	return &follower{s: s, dir: dir, dep: dep, fail: map[string]bool{}, noop: map[string]bool{}, depAtStart: map[string]string{}}
}

func (f *follower) record(ev string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
}

func (f *follower) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events)
}

func (f *follower) git(ctx context.Context, args ...string) (string, error) {
	return gitx.Run(ctx, f.dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
}

func (f *follower) follow(ctx context.Context, id string) (pipeline.Outcome, error) {
	bg := context.WithoutCancel(ctx)
	f.record("start " + id)
	defer f.record("end " + id)
	d := f.dep[id]
	dt, err := f.s.GetTask(bg, d)
	if err != nil {
		return pipeline.Outcome{}, err
	}
	f.mu.Lock()
	f.depAtStart[id] = dt.Status
	f.mu.Unlock()
	if f.fail[id] {
		return pipeline.Outcome{}, errors.New("move failed")
	}
	if f.noop[id] {
		return pipeline.Outcome{Status: store.TaskVerified}, nil
	}
	br, err := f.s.GetBranch(bg, id)
	if err != nil {
		return pipeline.Outcome{}, err
	}
	db, err := f.s.GetBranch(bg, d)
	if err != nil {
		return pipeline.Outcome{}, err
	}
	onto, err := f.git(bg, "rev-parse", db.Name)
	if err != nil {
		return pipeline.Outcome{}, err
	}
	if _, err := f.git(bg, "rebase", "-q", "--onto", onto, br.StartSHA, br.Name); err != nil {
		return pipeline.Outcome{}, err
	}
	head, err := f.git(bg, "rev-parse", "HEAD")
	if err != nil {
		return pipeline.Outcome{}, err
	}
	if _, err := f.git(bg, "checkout", "-q", "main"); err != nil {
		return pipeline.Outcome{}, err
	}
	f.record("moved " + id)
	br.BaseSHA, br.StartSHA, br.HeadSHA = onto, onto, head
	if err := f.s.SaveBranch(bg, br); err != nil {
		return pipeline.Outcome{}, err
	}
	if err := f.s.SetTaskStatus(bg, id, store.TaskRunning, store.PhaseGate, ""); err != nil {
		return pipeline.Outcome{}, err
	}
	f.record("gated " + id)
	if err := f.s.SetTaskStatus(bg, id, store.TaskVerified, "", ""); err != nil {
		return pipeline.Outcome{}, err
	}
	f.record("verified " + id)
	return pipeline.Outcome{Status: store.TaskVerified, HeadSHA: head}, nil
}

// newParentHead rewrites the commit of task id's branch so it gets a new head that does not
// contain the old one, and records the new head in the store, as a redo of the task does.
func newParentHead(t *testing.T, r *repo, s *store.Store, id string) string {
	t.Helper()
	br, err := s.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	r.git("checkout", "-q", br.Name)
	if err := os.WriteFile(filepath.Join(r.dir, "redo.txt"), []byte("redo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.git("add", "redo.txt")
	r.git("commit", "-q", "--amend", "-m", "redo")
	head := r.git("rev-parse", "HEAD")
	r.git("checkout", "-q", "main")
	br.HeadSHA = head
	if err := s.SaveBranch(context.Background(), br); err != nil {
		t.Fatal(err)
	}
	return head
}

func contains(t *testing.T, r *repo, ancestor, branch string) bool {
	t.Helper()
	ok, err := gitx.IsAncestor(context.Background(), r.dir, ancestor, branch)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestSchedulerFollowsVerifiedChildOfReverifiedParent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	r := newRepo(t)
	r.branch(s, a, "mill/a", r.git("rev-parse", "main"))
	oldA := r.git("rev-parse", "mill/a")
	r.branch(s, b, "mill/b", oldA)
	// a was reopened; b is verified on a's old head.
	setStatuses(t, s, store.TaskVerified, b)

	f := newFake(s, a)
	fl := newFollower(s, r.dir, map[string]string{b: a})
	cs := &countingSleep{}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, FollowTask: fl.follow, Sleep: cs.sleep, Out: out}
	ch, ended := swsRunGoal(ctx, sch, g, Options{RepoDir: r.dir, BaseBranch: "main"})

	if id := f.waitStartUntil(t, ended); id != a {
		t.Fatalf("first start = %s, want %s", id, a)
	}
	// a has a new head while it still runs: b is not followed until a is verified again.
	newA := newParentHead(t, r, s, a)
	cs.waitPolls(t, 5, ended)
	if got := fl.log(); len(got) != 0 {
		t.Fatalf("%s was followed while %s was running: %v\n%s", b, a, got, out.String())
	}
	if got := status(t, s, b).Status; got != store.TaskVerified {
		t.Fatalf("%s = %s while %s was running, want verified\n%s", b, got, a, out.String())
	}
	f.release[a] <- store.TaskVerified

	res := wait(t, ch, out.String, func() string { return taskStates(s, a, b) })
	log := out.String()
	if res.err != nil || res.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", res.res, res.err, log)
	}
	if got, want := fl.log(), []string{"start " + b, "moved " + b, "gated " + b, "verified " + b, "end " + b}; !slices.Equal(got, want) {
		t.Errorf("follow steps = %v, want %v\n%s", got, want, log)
	}
	if got := fl.depAtStart[b]; got != store.TaskVerified {
		t.Errorf("%s was followed while %s was %s, want verified", b, a, got)
	}
	if n := f.starts(b); n != 0 {
		t.Errorf("%s got %d implementer runs, want none\n%s", b, n, log)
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
	if !strings.Contains(log, b+": started: following the new head of "+a) {
		t.Errorf("log lacks the follow start of %s:\n%s", b, log)
	}
}

func TestSchedulerFollowsGrandchildAfterChildOntoItsNewHead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}}, task{id: "c", deps: []string{"b"}})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	r := newRepo(t)
	r.branch(s, a, "mill/a", r.git("rev-parse", "main"))
	r.branch(s, b, "mill/b", r.git("rev-parse", "mill/a"))
	oldB := r.git("rev-parse", "mill/b")
	r.branch(s, c, "mill/c", oldB)
	setStatuses(t, s, store.TaskVerified, b, c)

	f := newFake(s, a)
	fl := newFollower(s, r.dir, map[string]string{b: a, c: b})
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 3, RunTask: f.run, FollowTask: fl.follow, Sleep: pollSleep, Out: out}
	ch, ended := swsRunGoal(ctx, sch, g, Options{RepoDir: r.dir, BaseBranch: "main"})

	if id := f.waitStartUntil(t, ended); id != a {
		t.Fatalf("first start = %s, want %s", id, a)
	}
	newA := newParentHead(t, r, s, a)
	f.release[a] <- store.TaskVerified

	res := wait(t, ch, out.String, func() string { return taskStates(s, a, b, c) })
	log := out.String()
	if res.err != nil || res.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", res.res, res.err, log)
	}
	evs := fl.log()
	endB, startC := slices.Index(evs, "end "+b), slices.Index(evs, "start "+c)
	if endB < 0 || startC < 0 || startC < endB {
		t.Fatalf("follow steps = %v, want %s followed after %s's follow ended\n%s", evs, c, b, log)
	}
	if got := fl.depAtStart[c]; got != store.TaskVerified {
		t.Errorf("%s was followed while %s was %s, want verified", c, b, got)
	}
	newB := headOf(t, s, b)
	if newB == oldB || !contains(t, r, newA, newB) {
		t.Fatalf("%s's head %s is not on %s's new head %s", b, newB, a, newA)
	}
	if !contains(t, r, newB, "mill/c") || contains(t, r, oldB, "mill/c") {
		t.Errorf("mill/c is not on %s's new head %s\n%s", b, newB, log)
	}
	for _, id := range []string{b, c} {
		if n := f.starts(id); n != 0 {
			t.Errorf("%s got %d implementer runs, want none\n%s", id, n, log)
		}
		if got := status(t, s, id).Status; got != store.TaskVerified {
			t.Errorf("%s = %s, want verified", id, got)
		}
	}
}

func TestSchedulerFollowsAndFallsBackToImplementerWhenFollowFails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	r := newRepo(t)
	r.branch(s, a, "mill/a", r.git("rev-parse", "main"))
	r.branch(s, b, "mill/b", r.git("rev-parse", "mill/a"))
	setStatuses(t, s, store.TaskVerified, b)

	f := newFake(s, a)
	fl := newFollower(s, r.dir, map[string]string{b: a})
	fl.fail[b] = true
	// The implementer attempt starts re-prepared onto a's new head.
	m := &merger{dir: r.dir, branches: map[string][2]string{b: {"mill/b", "mill/a"}}}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, FollowTask: fl.follow, Sleep: pollSleep, Out: out}
	ch, ended := swsRunGoal(ctx, sch, g, Options{Reprepare: m.reprepare, RepoDir: r.dir, BaseBranch: "main"})

	if id := f.waitStartUntil(t, ended); id != a {
		t.Fatalf("first start = %s, want %s", id, a)
	}
	newA := newParentHead(t, r, s, a)
	f.release[a] <- store.TaskVerified
	if id := f.waitStartUntil(t, ended); id != b {
		t.Fatalf("second start = %s, want %s's implementer attempt", id, b)
	}

	res := wait(t, ch, out.String, func() string { return taskStates(s, a, b) })
	log := out.String()
	if res.err != nil || res.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", res.res, res.err, log)
	}
	if got, want := fl.log(), []string{"start " + b, "end " + b}; !slices.Equal(got, want) {
		t.Errorf("follow steps = %v, want %v\n%s", got, want, log)
	}
	if n := f.starts(b); n != 1 {
		t.Errorf("%s got %d implementer runs, want 1\n%s", b, n, log)
	}
	if got := requeuedEvents(t, s, b); !slices.Equal(got, []string{a}) {
		t.Errorf("%s task-requeued events name %v, want [%s]", b, got, a)
	}
	if !contains(t, r, newA, "mill/b") {
		t.Errorf("%s's implementer attempt did not start on %s's new head\n%s", b, a, log)
	}
	if want := fmt.Sprintf("%s: following the new head of %s failed; starting an implementer attempt instead", b, a); !strings.Contains(log, want) {
		t.Errorf("log lacks %q:\n%s", want, log)
	}
	if got := status(t, s, b).Status; got != store.TaskVerified {
		t.Errorf("%s = %s, want verified", b, got)
	}
}

func TestSchedulerFollowsAndFallsBackToImplementerWhenFollowLeavesOldHead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	r := newRepo(t)
	r.branch(s, a, "mill/a", r.git("rev-parse", "main"))
	r.branch(s, b, "mill/b", r.git("rev-parse", "mill/a"))
	setStatuses(t, s, store.TaskVerified, b)

	f := newFake(s, a)
	fl := newFollower(s, r.dir, map[string]string{b: a})
	// The follow reports verified but leaves b on a's old head.
	fl.noop[b] = true
	m := &merger{dir: r.dir, branches: map[string][2]string{b: {"mill/b", "mill/a"}}}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, FollowTask: fl.follow, Sleep: pollSleep, Out: out}
	ch, ended := swsRunGoal(ctx, sch, g, Options{Reprepare: m.reprepare, RepoDir: r.dir, BaseBranch: "main"})

	if id := f.waitStartUntil(t, ended); id != a {
		t.Fatalf("first start = %s, want %s", id, a)
	}
	newA := newParentHead(t, r, s, a)
	f.release[a] <- store.TaskVerified
	if id := f.waitStartUntil(t, ended); id != b {
		t.Fatalf("second start = %s, want %s's implementer attempt", id, b)
	}

	res := wait(t, ch, out.String, func() string { return taskStates(s, a, b) })
	log := out.String()
	if res.err != nil || res.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v\n%s", res.res, res.err, log)
	}
	if got, want := fl.log(), []string{"start " + b, "end " + b}; !slices.Equal(got, want) {
		t.Errorf("follow steps = %v, want %v (followed once)\n%s", got, want, log)
	}
	if n := f.starts(b); n != 1 {
		t.Errorf("%s got %d implementer runs, want 1\n%s", b, n, log)
	}
	if got := requeuedEvents(t, s, b); !slices.Equal(got, []string{a}) {
		t.Errorf("%s task-requeued events name %v, want [%s]", b, got, a)
	}
	if !contains(t, r, newA, "mill/b") {
		t.Errorf("%s's implementer attempt did not start on %s's new head\n%s", b, a, log)
	}
	if want := fmt.Sprintf("%s: following the new head of %s left its branch without that head; starting an implementer attempt instead", b, a); !strings.Contains(log, want) {
		t.Errorf("log lacks %q:\n%s", want, log)
	}
}
