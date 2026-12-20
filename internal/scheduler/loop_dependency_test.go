package scheduler

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
)

// loopSetup is a goal with a verified task "own" owning shared.go and a pending task "t"
// whose branch starts on main, so it does not contain own's head.
type loopSetup struct {
	s       *store.Store
	g       string
	r       *repo
	own, id string
	ownHead string
}

func newLoopSetup(t *testing.T) *loopSetup {
	t.Helper()
	s, g := newGoal(t, task{id: "own", owns: []string{"shared.go"}}, task{id: "t", owns: []string{"t.go"}})
	l := &loopSetup{s: s, g: g, r: newRepo(t), own: store.TaskID(g, "own"), id: store.TaskID(g, "t")}
	base := l.r.git("rev-parse", "main")
	l.r.branch(s, l.own, "mill/own", base)
	l.ownHead = strings.TrimSpace(l.r.git("rev-parse", "mill/own"))
	l.r.branch(s, l.id, "mill/t", base)
	setStatuses(t, s, store.TaskVerified, l.own)
	return l
}

// reprepare moves t's branch onto its dependency's head, as the real re-prepare does.
func (l *loopSetup) reprepare(ctx context.Context, t store.Task) error {
	if _, err := gitx.Run(ctx, l.r.dir, "branch", "-f", "mill/t", "mill/own"); err != nil {
		return err
	}
	return l.s.SaveBranch(ctx, store.Branch{TaskID: t.ID, Name: "mill/t", Base: "main", BaseSHA: l.ownHead, StartSHA: l.ownHead, HeadSHA: l.ownHead, Worktree: l.r.dir})
}

// loopRunner returns a decide function for the fake: each run of t records whether t's
// branch contains own's head, and the runs listed in loops end blocked after recording a
// task-loop event naming dependency.
func (l *loopSetup) loopRunner(t *testing.T, dependency string, loops map[int]bool) (func(string) (string, string, error), func() []bool) {
	var mu sync.Mutex
	var contains []bool
	decide := func(id string) (string, string, error) {
		if id != l.id {
			return store.TaskVerified, "", nil
		}
		ctx := context.Background()
		ok, err := gitx.IsAncestor(ctx, l.r.dir, l.ownHead, "mill/t")
		if err != nil {
			return "", "", err
		}
		mu.Lock()
		contains = append(contains, ok)
		n := len(contains)
		mu.Unlock()
		if !loops[n] {
			return store.TaskVerified, "", nil
		}
		reason := "the gate failed twice the same way on shared.go"
		if _, err := l.s.AppendEvent(ctx, pipeline.LoopEvent, "", id, map[string]any{
			"attempt": n, "kind": "gate", "reason": reason,
			"owners": map[string][]string{"shared.go": {l.own}}, "dependency": dependency,
		}); err != nil {
			return "", "", err
		}
		return store.TaskBlocked, reason, nil
	}
	runs := func() []bool {
		mu.Lock()
		defer mu.Unlock()
		return append([]bool(nil), contains...)
	}
	return decide, runs
}

func TestLoopDependencyAddedAndTaskRetriedOnItsHead(t *testing.T) {
	t.Parallel()
	l := newLoopSetup(t)
	f := newFake(l.s)
	decide, runs := l.loopRunner(t, l.own, map[int]bool{1: true})
	f.decide = decide
	out := &syncBuf{}
	sch := &Scheduler{Store: l.s, MaxParallel: 1, RunTask: f.run, Sleep: pollSleep, Out: out}
	res, err := sch.RunGoal(context.Background(), l.g, Options{Reprepare: l.reprepare, RepoDir: l.r.dir, BaseBranch: "main"})
	if err != nil || res.Status != store.GoalDone {
		t.Fatalf("run = %+v, %v\n%s", res, err, out.String())
	}
	if got := runs(); len(got) != 2 || got[0] || !got[1] {
		t.Errorf("runs of t on a branch containing own's head = %v, want [false true]\n%s", got, out.String())
	}
	deps, err := l.s.TaskDeps(context.Background(), l.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(deps) != 1 || deps[0] != l.own {
		t.Errorf("deps of t = %v, want [%s]", deps, l.own)
	}
	tk, err := l.s.GetTask(context.Background(), l.id)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskVerified {
		t.Errorf("t is %s, want verified", tk.Status)
	}
	if want := l.id + ": loop: added dependency " + l.own + ", moving onto it and retrying once"; !strings.Contains(out.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, out.String())
	}
	if !hasStatusEvent(t, l.s, l.id, store.TaskPending, "retry after adding dependency "+l.own+" (loop)") {
		t.Errorf("t was not set pending with the loop retry reason")
	}
}

func TestLoopDependencySecondLoopStaysBlocked(t *testing.T) {
	t.Parallel()
	l := newLoopSetup(t)
	f := newFake(l.s)
	decide, runs := l.loopRunner(t, l.own, map[int]bool{1: true, 2: true})
	f.decide = decide
	out := &syncBuf{}
	sch := &Scheduler{Store: l.s, MaxParallel: 1, RunTask: f.run, Sleep: pollSleep, Out: out}
	res, err := sch.RunGoal(context.Background(), l.g, Options{Reprepare: l.reprepare, RepoDir: l.r.dir, BaseBranch: "main"})
	if err != nil || res.Status != store.GoalBlocked {
		t.Fatalf("run = %+v, %v\n%s", res, err, out.String())
	}
	if got := runs(); len(got) != 2 {
		t.Errorf("t ran %d times, want 2\n%s", len(got), out.String())
	}
	deps, err := l.s.TaskDeps(context.Background(), l.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(deps) != 1 {
		t.Errorf("deps of t = %v, want only the first loop dependency", deps)
	}
	tk, err := l.s.GetTask(context.Background(), l.id)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked || !strings.Contains(tk.Reason, "shared.go") {
		t.Errorf("t is %s (%q), want blocked with its loop reason", tk.Status, tk.Reason)
	}
	if !strings.Contains(out.String(), l.id+": loop: not retrying with dependency "+l.own+": ") {
		t.Errorf("log does not say why mill did not retry:\n%s", out.String())
	}
	if n := strings.Count(out.String(), ": loop: added dependency"); n != 1 {
		t.Errorf("log names %d added dependencies, want 1:\n%s", n, out.String())
	}
}

func TestLoopDependencyNoneLeavesTaskBlocked(t *testing.T) {
	t.Parallel()
	l := newLoopSetup(t)
	f := newFake(l.s)
	decide, runs := l.loopRunner(t, "", map[int]bool{1: true})
	f.decide = decide
	out := &syncBuf{}
	sch := &Scheduler{Store: l.s, MaxParallel: 1, RunTask: f.run, Sleep: pollSleep, Out: out}
	res, err := sch.RunGoal(context.Background(), l.g, Options{Reprepare: l.reprepare, RepoDir: l.r.dir, BaseBranch: "main"})
	if err != nil || res.Status != store.GoalBlocked {
		t.Fatalf("run = %+v, %v\n%s", res, err, out.String())
	}
	if got := runs(); len(got) != 1 {
		t.Errorf("t ran %d times, want 1\n%s", len(got), out.String())
	}
	deps, err := l.s.TaskDeps(context.Background(), l.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(deps) != 0 {
		t.Errorf("deps of t = %v, want none", deps)
	}
	if strings.Contains(out.String(), ": loop: ") {
		t.Errorf("log mentions a loop dependency:\n%s", out.String())
	}
}

// hasStatusEvent reports whether task id has a task-status event to status with reason.
func hasStatusEvent(t *testing.T, s *store.Store, id, status, reason string) bool {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.Kind == "task-status" && strings.Contains(string(e.Data), `"`+status+`"`) && strings.Contains(string(e.Data), reason) {
			return true
		}
	}
	return false
}
