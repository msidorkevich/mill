package cli

import (
	"context"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// mtRepo has goal g1 with publish = "auto", a bare remote and two independent tasks: p, which
// verifies and publishes at once, and q, whose gate is held at barrier "g1-q".
func mtRepo(t *testing.T) (root, bare string, g *gates) {
	t.Helper()
	g = newGates(t)
	root = schedRepo(t, schedScript(map[string]string{"g1/p": "p.txt", "g1/q": "q.txt"}), 2)
	path := project.PathsAt(root).Config
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.Replace(string(data), `publish = "manual"`, `publish = "auto"`, 1)
	if cfg == string(data) {
		t.Fatalf("config has no publish = \"manual\" to change:\n%s", data)
	}
	if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	approvePlan(t, root, "g1", schedPlan(t, g, "Timer",
		schedTask{id: "p", file: "p.txt"},
		schedTask{id: "q", file: "q.txt", barrier: "g1-q"}))
	return root, addRemote(t, root), g
}

// mtStart starts `mill run g1` with watching enabled, the given merge wait and millisecond
// keep waits. At cleanup every barrier is released, ctx is cancelled and the run waited for.
func mtStart(t *testing.T, ctx context.Context, root string, g *gates, mergeWait func(context.Context, time.Duration) bool) *asyncRun {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	r := startAsyncRun(func(stdout, stderr io.Writer) int {
		return Run(ctx, Env{Stdout: stdout, Stderr: stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
			KeepWait: func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }, MergeWait: mergeWait, RunWatch: true}, []string{"run", "g1"})
	})
	t.Cleanup(func() {
		g.release(t, "all")
		cancel()
		r.finish(t)
	})
	return r
}

func TestRunMergeTimerLandsMergeWhileAnotherTaskIsInItsGate(t *testing.T) {
	t.Parallel()
	root, bare, g := mtRepo(t)
	s := openTestStore(t, root)
	r := mtStart(t, context.Background(), root, g, func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) })

	waitHeld(t, s, r, "g1/q")
	waitStatus(t, s, r, "g1/p", store.TaskPublished)
	mergeReview(t, forge(t, bare), "g1/p")
	waitStatus(t, s, r, "g1/p", store.TaskLanded)
	// The timer prints its line once the landing is stored. When p merges between a check and
	// its keeper step, the step's sync, which fetches too, lands p and prints the line instead.
	waitSched(t, r, "the timer to report g1/p landed", func() bool {
		out := r.stdout.String()
		return strings.Contains(out, "g1/p: merged on the forge; landed") || strings.Contains(out, "g1/p: landed in ")
	})
	// The timer landed p while q's gate still runs: the run has not reached its summary.
	if st, ph := statusOf(t, s, "g1/q"); st != store.TaskRunning || ph != store.PhaseGate {
		t.Fatalf("g1/q = %s/%s after g1/p landed, want running in its gate", st, ph)
	}
	if out := r.stdout.String(); strings.Contains(out, "Done:") {
		t.Errorf("output does not show the timer landing g1/p before the summary:\n%s", out)
	}

	g.release(t, "g1-q")
	waitStatus(t, s, r, "g1/q", store.TaskPublished)
	mergeReview(t, forge(t, bare), "g1/q")
	if code := r.finish(t); code != ExitOK {
		t.Fatalf("run = %d\nstdout: %s\nstderr: %s", code, r.stdout, r.stderr)
	}
	if out := r.stdout.String(); !strings.Contains(out, "Landed: g1") {
		t.Errorf("the run did not watch g1 until it landed:\n%s", out)
	}
}

func TestRunMergeTimerStartsWithTheRunAndStopsOnCancel(t *testing.T) {
	t.Parallel()
	root, _, g := mtRepo(t)
	s := openTestStore(t, root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	var exited atomic.Bool
	waiting := make(chan struct{})
	var once sync.Once
	// The first wait passes, so the timer checks twice; the second blocks until the run ends.
	wait := func(ctx context.Context, _ time.Duration) bool {
		if calls.Add(1) == 1 {
			return rwSleep(ctx)
		}
		once.Do(func() { close(waiting) })
		<-ctx.Done()
		exited.Store(true)
		return false
	}
	r := mtStart(t, ctx, root, g, wait)

	waitHeld(t, s, r, "g1/q")
	runwReceive(t, "the merge timer to check twice while g1/q is in its gate", runwOutput(r.stdout, r.stderr), waiting)
	if st, ph := statusOf(t, s, "g1/q"); st != store.TaskRunning || ph != store.PhaseGate {
		t.Fatalf("g1/q = %s/%s, want running in its gate while the timer runs", st, ph)
	}

	cancel()
	r.finish(t)
	if !exited.Load() {
		t.Error("mill run returned before its merge timer stopped")
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("merge waits = %d, want 2", n)
	}
	if rwLockHeld(t, root) {
		t.Error("the run lock is still held after the run was cancelled")
	}
}

// stop waits for the timer and for the keeper pass a check started: the pass, held until the
// timer's wait ends, has ended when stop returns.
func TestRunMergeTimerStopWaitsForARunningPass(t *testing.T) {
	t.Parallel()
	root, _, _ := mtRepo(t)
	s := openTestStore(t, root)
	paths := project.PathsAt(root)
	cfg, err := config.Load(paths.Config)
	if err != nil {
		t.Fatal(err)
	}
	waiting, timerEnded := make(chan struct{}), make(chan struct{})
	var once sync.Once
	wait := func(ctx context.Context, _ time.Duration) bool {
		once.Do(func() { close(waiting) })
		<-ctx.Done()
		close(timerEnded)
		return false
	}
	env := Env{Stdout: &syncBuffer{}, Stderr: &syncBuffer{}, Dir: root, MergeWait: wait}
	step := &runKeeperStep{env: env, s: s, cfg: cfg, paths: paths}
	var passEnded atomic.Bool
	var startOnce sync.Once
	passStarted := make(chan struct{})
	// The check kicks the loop while this pass runs, so it runs once more after it.
	step.passing.kick(context.Background(), func(context.Context) {
		startOnce.Do(func() { close(passStarted) })
		<-timerEnded
		passEnded.Store(true)
	})
	testenv.Receive(t, "the held pass to start", passStarted)

	stop := startMergeTimer(context.Background(), env, s, cfg, paths, "", nil, step)
	testenv.Receive(t, "the timer to check and wait", waiting)
	stop()
	select {
	case <-timerEnded:
	default:
		t.Error("stop returned before the timer's wait ended")
	}
	if !passEnded.Load() {
		t.Error("stop returned before the running keeper pass ended")
	}
}

// A pass the run's loop asks for after a merge check queued its keeper pass (passSince) waits
// for that pass, including one queued behind a running pass, instead of running one of its own
// that repeats it.
func TestPassSinceWaitsForTheQueuedPassOfAMergeCheck(t *testing.T) {
	t.Parallel()
	var l passLoop
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var ended atomic.Int64
	pass := func(context.Context) {
		started <- struct{}{}
		<-release
		ended.Add(1)
	}
	l.kick(context.Background(), pass)
	testenv.Receive(t, "the first pass to start", started)
	l.kick(context.Background(), pass) // queued behind the running pass
	waited := make(chan int64)
	go func() {
		l.waitQueued()
		waited <- ended.Load()
	}()
	close(release)
	if n := testenv.Receive(t, "waitQueued to return", waited); n != 2 {
		t.Errorf("passes ended when waitQueued returned = %d, want 2: the queued pass too", n)
	}
	l.wait()
}

// The run's tasks do not wait for the merge timer's first check: a task runs to published while
// that check is held, and the check runs once it is let go.
func TestRunStartsATaskWhileTheFirstMergeCheckIsHeld(t *testing.T) {
	t.Parallel()
	root, _, g := mtRepo(t)
	s := openTestStore(t, root)
	var held sync.Mutex
	held.Lock()
	var unlockOnce sync.Once
	unlock := func() { unlockOnce.Do(held.Unlock) }
	checked := make(chan struct{})
	var checkedOnce sync.Once
	ctx, cancel := context.WithCancel(context.Background())
	r := startAsyncRun(func(stdout, stderr io.Writer) int {
		return Run(ctx, Env{Stdout: stdout, Stderr: stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
			KeepWait: func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }, RunWatch: true, mergeCheckLock: &held,
			MergeWait: func(ctx context.Context, _ time.Duration) bool {
				checkedOnce.Do(func() { close(checked) })
				<-ctx.Done()
				return false
			}}, []string{"run", "g1"})
	})
	t.Cleanup(func() {
		unlock()
		g.release(t, "all")
		cancel()
		r.finish(t)
	})

	waitStatus(t, s, r, "g1/p", store.TaskPublished)
	unlock()
	runwReceive(t, "the merge timer's first check to end once let go", runwOutput(r.stdout, r.stderr), checked)
}
