package scheduler

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// stackLog is an ordered, concurrency-safe record of what the stacked-task tests saw.
type stackLog struct {
	mu sync.Mutex
	ev []string
}

func (l *stackLog) add(e string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ev = append(l.ev, e)
}

func (l *stackLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.ev)
}

func (l *stackLog) index(e string) int { return slices.Index(l.list(), e) }

// stackRunner returns a RunTask: the first run of b stacks it on a (a becomes its dependency
// and it goes back to pending); every other run ends verified, a after release is closed.
func stackRunner(s *store.Store, l *stackLog, a, b string, release chan struct{}, stacked chan struct{}) func(context.Context, string) (pipeline.Outcome, error) {
	var mu sync.Mutex
	bRuns := 0
	return func(ctx context.Context, id string) (pipeline.Outcome, error) {
		bg := context.WithoutCancel(ctx)
		mu.Lock()
		first := id == b && bRuns == 0
		if id == b {
			bRuns++
		}
		n := bRuns
		mu.Unlock()
		if id == b {
			l.add("start b#" + string(rune('0'+n)))
		} else {
			l.add("start a")
		}
		if err := s.SetTaskStatus(bg, id, store.TaskRunning, store.PhaseImplement, ""); err != nil {
			return pipeline.Outcome{}, err
		}
		if first {
			if err := s.SetTaskStatus(bg, b, store.TaskPending, "", "stacked on "+a); err != nil {
				return pipeline.Outcome{}, err
			}
			if err := s.AddTaskDeps(bg, b, []string{a}); err != nil {
				return pipeline.Outcome{}, err
			}
			l.add("end b#1")
			if stacked != nil {
				close(stacked)
			}
			return pipeline.Outcome{Status: store.TaskPending, Reason: "stacked on " + a, Stacked: a}, nil
		}
		if id == a && release != nil {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		if err := s.SetTaskStatus(bg, id, store.TaskVerified, "", ""); err != nil {
			return pipeline.Outcome{}, err
		}
		if id == a {
			l.add("end a")
		}
		return pipeline.Outcome{Status: store.TaskVerified}, nil
	}
}

type stackFixture struct {
	s    *store.Store
	r    *repo
	g    string
	a, b string
	l    *stackLog
	m    *merger
}

func stackNew(t *testing.T) stackFixture {
	t.Helper()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	f := stackFixture{s: s, r: newRepo(t), g: g, a: store.TaskID(g, "a"), b: store.TaskID(g, "b"), l: &stackLog{}}
	main := f.r.git("rev-parse", "main")
	f.r.branch(s, f.a, "mill/a", main)
	f.r.branch(s, f.b, "mill/b", main)
	f.m = &merger{dir: f.r.dir, branches: map[string][2]string{f.b: {"mill/b", "mill/a"}}}
	return f
}

func (f stackFixture) reprepare(ctx context.Context, t store.Task) error {
	f.l.add("reprepare " + strings.TrimPrefix(t.ID, f.g+"/"))
	return f.m.reprepare(ctx, t)
}

func TestStackedTaskOnVerifiedSiblingIsRebasedOnceAndStartedAgain(t *testing.T) {
	t.Parallel()
	f := stackNew(t)
	setStatuses(t, f.s, store.TaskVerified, f.a)
	var out syncBuf
	sch := &Scheduler{Store: f.s, MaxParallel: 2, Out: &out, Sleep: pollSleep,
		RunTask: stackRunner(f.s, f.l, f.a, f.b, nil, nil)}
	ch := runAsync(context.Background(), sch, f.g, Options{Reprepare: f.reprepare, RepoDir: f.r.dir, BaseBranch: "main"})
	r := wait(t, ch, func() string { return strings.Join(f.l.list(), ",") + out.String() })
	if r.err != nil {
		t.Fatal(r.err)
	}
	if got := status(t, f.s, f.b).Status; got != store.TaskVerified {
		t.Errorf("b is %s, want verified; log %v\n%s", got, f.l.list(), out.String())
	}
	want := []string{"start b#1", "end b#1", "reprepare b", "start b#2"}
	if got := f.l.list(); !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
	if !strings.Contains(out.String(), "stacked on "+f.a+"; rebasing onto it") {
		t.Errorf("log lacks the rebasing line:\n%s", out.String())
	}
}

func TestStackedTaskOnRunningSiblingWaitsForItThenIsRebased(t *testing.T) {
	t.Parallel()
	f := stackNew(t)
	release, stacked := make(chan struct{}), make(chan struct{})
	var out syncBuf
	sch := &Scheduler{Store: f.s, MaxParallel: 2, Out: &out, Sleep: pollSleep,
		RunTask: stackRunner(f.s, f.l, f.a, f.b, release, stacked)}
	ch, ended := swsRunGoal(context.Background(), sch, f.g, Options{Reprepare: f.reprepare, RepoDir: f.r.dir, BaseBranch: "main"})
	testenv.ReceiveUntil(t, "b to end stacked", stacked, ended)
	// Release the sibling only once the scheduler has seen b's stacked outcome.
	testenv.EventuallyUntil(t, "the scheduler to report b's stacked outcome", func() bool {
		return strings.Contains(out.String(), "it starts again once")
	}, ended)
	close(release)
	r := wait(t, ch, func() string { return strings.Join(f.l.list(), ",") + out.String() })
	if r.err != nil {
		t.Fatal(r.err)
	}
	if got := status(t, f.s, f.b).Status; got != store.TaskVerified {
		t.Errorf("b is %s, want verified; log %v\n%s", got, f.l.list(), out.String())
	}
	ea, rp, sb := f.l.index("end a"), f.l.index("reprepare b"), f.l.index("start b#2")
	if ea < 0 || rp < 0 || sb < 0 || ea > rp || rp > sb {
		t.Errorf("want end a, reprepare b, start b#2 in that order; events %v", f.l.list())
	}
	if !strings.Contains(out.String(), "stacked on "+f.a+"; it starts again once "+f.a+" is verified") {
		t.Errorf("log lacks the waiting line:\n%s", out.String())
	}
}

func TestStackedTaskWithoutRepreparehookIsBlockedNamingTaskRebase(t *testing.T) {
	t.Parallel()
	f := stackNew(t)
	setStatuses(t, f.s, store.TaskVerified, f.a)
	sch := &Scheduler{Store: f.s, MaxParallel: 2, Sleep: pollSleep,
		RunTask: stackRunner(f.s, f.l, f.a, f.b, nil, nil)}
	r := wait(t, runAsync(context.Background(), sch, f.g, Options{RepoDir: f.r.dir, BaseBranch: "main"}))
	if r.err != nil {
		t.Fatal(r.err)
	}
	b := status(t, f.s, f.b)
	if b.Status != store.TaskBlocked || !strings.Contains(b.Reason, "mill task rebase "+f.b) {
		t.Errorf("b is %s (%q), want blocked with a reason naming `mill task rebase %s`", b.Status, b.Reason, f.b)
	}
	if got := f.l.list(); !slices.Equal(got, []string{"start b#1", "end b#1"}) {
		t.Errorf("events = %v, want b to run once", got)
	}
}
