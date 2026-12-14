package cli

import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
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
	r := &asyncRun{stdout: &syncBuffer{}, stderr: &syncBuffer{}, done: make(chan int, 1)}
	env := Env{Stdout: r.stdout, Stderr: r.stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		KeepWait: func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }, MergeWait: mergeWait, RunWatch: true}
	go func() {
		r.done <- Run(ctx, env, []string{"run", "g1"})
	}()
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
	// its restack step, the step's sync, which fetches too, lands p and prints the line instead.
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
	select {
	case <-waiting:
	case <-time.After(schedHangLimit):
		t.Fatalf("the merge timer did not check twice while g1/q was in its gate\nstdout: %s", r.stdout)
	}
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
