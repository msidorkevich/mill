package scheduler

import (
	"context"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/reach"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

const baseHead = "1111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// dirReach is a BaseReach whose paths reach their own directories, prefixed with the module
// path, and that counts its calls per head and first path.
type dirReach struct {
	mu    sync.Mutex
	calls map[string]int
}

func newDirReach() *dirReach { return &dirReach{calls: map[string]int{}} }

func (d *dirReach) reach(ctx context.Context, head string, paths []string) (reach.Result, error) {
	d.mu.Lock()
	d.calls[head+" "+strings.Join(paths, ",")]++
	d.mu.Unlock()
	var res reach.Result
	for _, p := range paths {
		res.Packages = append(res.Packages, "example.com/m/"+path.Dir(p))
	}
	return res, nil
}

func (d *dirReach) callsOf(head string, paths ...string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls[head+" "+strings.Join(paths, ",")]
}

// countSleep is pollSleep counting its calls, so a test can wait for later polls.
type countSleep struct{ n atomic.Int64 }

func (c *countSleep) sleep(ctx context.Context, d time.Duration) error {
	c.n.Add(1)
	return pollSleep(ctx, d)
}

// waitPolls waits until the run has slept n more times, failing at once when end, the run,
// has ended first.
func (c *countSleep) waitPolls(t *testing.T, n int64, end testenv.End) {
	t.Helper()
	from := c.n.Load()
	testenv.EventuallyUntil(t, "more polls", func() bool { return c.n.Load() >= from+n }, end)
}

func recordBase(t *testing.T, s *store.Store, root string, b store.BaseCI) {
	t.Helper()
	if _, err := s.RecordBaseCI(context.Background(), root, b); err != nil {
		t.Fatal(err)
	}
}

func redBase(head string, checks ...store.BaseCICheck) store.BaseCI {
	return store.BaseCI{Branch: "master", HeadSHA: head, State: store.BaseCIRed, Checks: checks}
}

func namedCheck(tests ...store.BaseCITest) store.BaseCICheck {
	return store.BaseCICheck{Name: "check", Tests: tests, Named: true}
}

func waitReasonOf(t *testing.T, s *store.Store, id string) string {
	t.Helper()
	return status(t, s, id).WaitReason
}

func TestBaseHoldHoldsReachingTaskUntilGreenAndStartsOthers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	s, g := newGoal(t, task{id: "a", owns: []string{"internal/a/**"}}, task{id: "b", owns: []string{"internal/b/b.go"}})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	recordBase(t, s, root, redBase(baseHead, namedCheck(
		store.BaseCITest{Pkg: "example.com/m/internal/a", Name: "TestA"},
		store.BaseCITest{Pkg: "example.com/m/internal/c", Name: "TestC"})))
	f := newFake(s)
	dr := newDirReach()
	cs := &countSleep{}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Out: out, Sleep: cs.sleep}
	ch, ended := swsRunAllAsync(ctx, sch, RunOptions{Goal: g, PollInterval: time.Millisecond,
		Options: Options{RepoDir: root, BaseReach: dr.reach}})

	if got := f.waitStartUntil(t, ended); got != b {
		t.Fatalf("first start = %s, want %s (a is held by the red base)", got, b)
	}
	testenv.EventuallyUntil(t, "b verified and a held", func() bool {
		return status(t, s, b).Status == store.TaskVerified && strings.HasPrefix(waitReasonOf(t, s, a), store.BaseRedWaitPrefix)
	}, ended)
	want := "base branch red: master at 1111111 fails example.com/m/internal/a TestA; starts when it is green"
	if got := waitReasonOf(t, s, a); got != want {
		t.Errorf("wait reason of a = %q, want %q", got, want)
	}
	if got := status(t, s, a).Status; got != store.TaskPending {
		t.Errorf("a = %s while the base is red, want pending", got)
	}
	if got := waitReasonOf(t, s, b); got != "" {
		t.Errorf("wait reason of b = %q, want none", got)
	}

	recordBase(t, s, root, store.BaseCI{Branch: "master", HeadSHA: baseHead, State: store.BaseCIGreen})
	r := waitUnreachRun(t, ch, out)
	if r.err != nil || len(r.res.Goals) != 1 || r.res.Goals[0].Status != store.GoalDone {
		t.Fatalf("run = %+v, %v; want the goal done\n%s", r.res, r.err, out)
	}
	if got := status(t, s, a); got.Status != store.TaskVerified || got.WaitReason != "" {
		t.Errorf("a = %s with wait reason %q after green, want verified with none", got.Status, got.WaitReason)
	}
}

func TestBaseHoldRunsReachOncePerTaskPerHead(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	root := t.TempDir()
	s, g := newGoal(t, task{id: "a", owns: []string{"internal/a/**"}})
	a := store.TaskID(g, "a")
	check := namedCheck(store.BaseCITest{Pkg: "example.com/m/internal/a", Name: "TestA"})
	recordBase(t, s, root, redBase(baseHead, check))
	f := newFake(s)
	dr := newDirReach()
	cs := &countSleep{}
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Out: out, Sleep: cs.sleep}
	ch, ended := swsRunAllAsync(ctx, sch, RunOptions{Goal: g, PollInterval: time.Millisecond,
		Options: Options{RepoDir: root, BaseReach: dr.reach}})

	testenv.EventuallyUntil(t, "a held", func() bool { return strings.HasPrefix(waitReasonOf(t, s, a), store.BaseRedWaitPrefix) }, ended)
	cs.waitPolls(t, 5, ended)
	if n := dr.callsOf(baseHead, "internal/a/"); n != 1 {
		t.Errorf("reach calls for a at the first head = %d, want 1", n)
	}

	next := "2222222bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	recordBase(t, s, root, redBase(next, check))
	testenv.EventuallyUntil(t, "a held at the new head", func() bool { return strings.Contains(waitReasonOf(t, s, a), " at 2222222 ") }, ended)
	cs.waitPolls(t, 5, ended)
	if n := dr.callsOf(next, "internal/a/"); n != 1 {
		t.Errorf("reach calls for a at the new head = %d, want 1", n)
	}
	if n := dr.callsOf(baseHead, "internal/a/"); n != 1 {
		t.Errorf("reach calls for a at the first head = %d after the head moved, want still 1", n)
	}
	cancel()
	waitUnreachRun(t, ch, out)
	if got := status(t, s, a).Status; got != store.TaskPending {
		t.Errorf("a = %s, want pending: it never started", got)
	}
}

func TestBaseHoldUnknownReachHoldsEveryNonDocsTask(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	root := t.TempDir()
	s, g := newGoal(t, task{id: "a", owns: []string{"internal/a/**"}}, task{id: "b", owns: []string{"internal/b/b.go"}},
		task{id: "c", owns: []string{"docs/c.md"}})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	recordBase(t, s, root, redBase(baseHead, namedCheck(store.BaseCITest{Pkg: "example.com/m/internal/z", Name: "TestZ"})))
	f := newFake(s)
	out := &syncBuf{}
	// No BaseReach: without ci_reach_cmd the reach of code owns is Unknown.
	sch := &Scheduler{Store: s, MaxParallel: 3, RunTask: f.run, Out: out, Sleep: pollSleep}
	ch, ended := swsRunAllAsync(ctx, sch, RunOptions{Goal: g, PollInterval: time.Millisecond, Options: Options{RepoDir: root}})

	if got := f.waitStartUntil(t, ended); got != c {
		t.Fatalf("first start = %s, want the docs task %s", got, c)
	}
	testenv.EventuallyUntil(t, "a and b held", func() bool {
		return strings.HasPrefix(waitReasonOf(t, s, a), store.BaseRedWaitPrefix) && strings.HasPrefix(waitReasonOf(t, s, b), store.BaseRedWaitPrefix)
	}, ended)
	if got := waitReasonOf(t, s, a); !strings.Contains(got, "example.com/m/internal/z TestZ") {
		t.Errorf("wait reason of a = %q, want it to name the failing test", got)
	}
	cancel()
	waitUnreachRun(t, ch, out)
	for _, id := range []string{a, b} {
		if got := status(t, s, id).Status; got != store.TaskPending {
			t.Errorf("%s = %s, want pending: it never started", id, got)
		}
	}
	if got := status(t, s, c).Status; got != store.TaskVerified {
		t.Errorf("docs task = %s, want verified", got)
	}
}

func TestBaseHoldFailureWithoutPackagesHoldsEveryNonDocsTask(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	root := t.TempDir()
	s, g := newGoal(t, task{id: "a", owns: []string{"internal/a/**"}}, task{id: "c", owns: []string{"docs/c.md"}})
	a, c := store.TaskID(g, "a"), store.TaskID(g, "c")
	recordBase(t, s, root, redBase(baseHead, store.BaseCICheck{Name: "lint", Named: false}))
	f := newFake(s)
	out := &syncBuf{}
	docs := func(ctx context.Context, head string, paths []string) (reach.Result, error) {
		if len(paths) == 1 && strings.HasPrefix(paths[0], "docs/") {
			return reach.Result{DocsOnly: true}, nil
		}
		return reach.Result{Packages: []string{"internal/other"}}, nil
	}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Out: out, Sleep: pollSleep}
	ch, ended := swsRunAllAsync(ctx, sch, RunOptions{Goal: g, PollInterval: time.Millisecond,
		Options: Options{RepoDir: root, BaseReach: docs}})

	if got := f.waitStartUntil(t, ended); got != c {
		t.Fatalf("first start = %s, want the docs task %s", got, c)
	}
	testenv.EventuallyUntil(t, "a held", func() bool { return strings.HasPrefix(waitReasonOf(t, s, a), store.BaseRedWaitPrefix) }, ended)
	if got, want := waitReasonOf(t, s, a), "base branch red: master at 1111111 fails lint; starts when it is green"; got != want {
		t.Errorf("wait reason of a = %q, want %q", got, want)
	}
	cancel()
	waitUnreachRun(t, ch, out)
	if got := status(t, s, a).Status; got != store.TaskPending {
		t.Errorf("a = %s, want pending: it never started", got)
	}
}

func TestBaseHoldDefaultReachRunsTheConfiguredReachCommand(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := newRepo(t)
	head := strings.TrimSpace(r.git("rev-parse", "HEAD"))
	s, g := newGoal(t, task{id: "a", owns: []string{"internal/a/**"}}, task{id: "b", owns: []string{"internal/b/b.go"}})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	recordBase(t, s, r.dir, redBase(head, namedCheck(store.BaseCITest{Pkg: "example.com/m/internal/a", Name: "TestA"})))
	f := newFake(s)
	out := &syncBuf{}
	// Each changed path reaches its own directory.
	cfg := &config.Config{CIReachCmd: `sed 's|/[^/]*$||' "$MILL_GATE_CHANGED_FILES"`}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Out: out, Sleep: pollSleep}
	ch, ended := swsRunAllAsync(ctx, sch, RunOptions{Goal: g, PollInterval: time.Millisecond,
		Options: Options{RepoDir: r.dir, ReachConfig: cfg}})

	if got := f.waitStartUntil(t, ended); got != b {
		t.Fatalf("first start = %s, want %s: its owns reach no failing package\n%s", got, b, out)
	}
	testenv.EventuallyUntil(t, "b verified and a held", func() bool {
		return status(t, s, b).Status == store.TaskVerified && strings.HasPrefix(waitReasonOf(t, s, a), store.BaseRedWaitPrefix)
	}, ended)
	if got := waitReasonOf(t, s, a); !strings.Contains(got, "example.com/m/internal/a TestA") {
		t.Errorf("wait reason of a = %q, want it to name the failing test", got)
	}
	cancel()
	waitUnreachRun(t, ch, out)
	if got := status(t, s, a).Status; got != store.TaskPending {
		t.Errorf("a = %s, want pending: it never started", got)
	}
}
