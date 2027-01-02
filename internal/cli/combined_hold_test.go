package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/sleepwatch"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// chHoldUnreachable sets the unreachable run hold of the repository at root.
func chHoldUnreachable(t *testing.T, root string) {
	t.Helper()
	h := store.RunHold{Kind: store.RunHoldUnreachable, What: "origin cannot be reached", Since: time.Now(), PID: os.Getpid()}
	if err := openTestStore(t, root).SetRunHold(context.Background(), root, h); err != nil {
		t.Fatal(err)
	}
}

// chClearHold clears the run hold of the repository at root.
func chClearHold(t *testing.T, root string) {
	t.Helper()
	if err := openTestStore(t, root).ClearRunHold(context.Background(), root); err != nil {
		t.Fatal(err)
	}
}

// chSleepClock is a sleepwatch clock whose wall clock jumps ahead of the monotonic one when
// the test makes the machine sleep.
type chSleepClock struct {
	mu   sync.Mutex
	wall time.Time
}

func (c *chSleepClock) read() sleepwatch.Reading {
	c.mu.Lock()
	defer c.mu.Unlock()
	return sleepwatch.Reading{Wall: c.wall}
}

// sleep moves the wall clock on by an hour while the monotonic clock stands still.
func (c *chSleepClock) sleep() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = c.wall.Add(time.Hour)
}

// chInjectSleep makes the combined checks' hold detect sleep on the returned clock. The
// callers are not parallel: they replace combinedSleepWatch.
func chInjectSleep(t *testing.T) *chSleepClock {
	t.Helper()
	clk := &chSleepClock{wall: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	orig := combinedSleepWatch
	combinedSleepWatch = func() *sleepwatch.Watch { return &sleepwatch.Watch{Clock: clk.read} }
	t.Cleanup(func() { combinedSleepWatch = orig })
	return clk
}

// chRunGateQueue runs the queued gate commands of s, as `mill run` does, until the test ends
// or ctx ends. A keeper pass driven directly (runKeeperStep.checkPass) queues its combined
// check's probe as a gate command and waits for it.
func chRunGateQueue(t *testing.T, ctx context.Context, s *store.Store, cfg config.Config, paths project.Paths) {
	t.Helper()
	execCtx, stopExec := context.WithCancel(ctx)
	execDone := make(chan error, 1)
	exec := &gatecmd.Executor{
		Deps: gatecmd.Deps{Store: s, Config: func() config.Config { return cfg }, Paths: paths, Host: host.NewExec(),
			Home: t.TempDir()},
		Claimer: store.NewClaimer("gate-executor"),
		Poll:    groupBPoll,
	}
	go func() { execDone <- exec.Run(execCtx) }()
	t.Cleanup(func() {
		stopExec()
		if err := <-execDone; err != nil {
			t.Errorf("gate executor: %v", err)
		}
	})
}

// Not parallel: it replaces combinedSleepWatch, so no parallel test sees a slept machine.
func TestCombinedHoldDefersRunMergeTickWhileUnreachable(t *testing.T) {
	chInjectSleep(t) // the machine stays awake
	root := keepRepo(t, "true")
	paths := project.PathsAt(root)
	cfg, err := config.Load(paths.Config)
	if err != nil {
		t.Fatal(err)
	}
	out := &syncBuffer{}
	env := Env{Stdout: out, Stderr: &syncBuffer{}, Dir: root}
	env.liveConfig = func() config.Config { return cfg }
	s := openTestStore(t, root)
	step := &runKeeperStep{env: env, s: s, cfg: cfg, paths: paths, claimer: store.NewClaimer("run-sync")}
	if err := step.start(scheduler.NewAgentSlots(cfg.MaxParallel), agentcmd.NewDesk()); err != nil {
		t.Fatal(err)
	}
	ctx := testenv.HangContext(t)
	// The combined check queues its probe as a gate command: run the queue as `mill run` does.
	chRunGateQueue(t, ctx, s, cfg, paths)

	chHoldUnreachable(t, root)
	step.checkPass(ctx)
	step.checkPass(ctx)
	text := out.String()
	if strings.Contains(text, "Combined check:") {
		t.Errorf("a combined check ran while the remote was unreachable:\n%s", text)
	}
	if n := strings.Count(text, "combined check deferred: unreachable: origin cannot be reached\n"); n != 1 {
		t.Errorf("the deferral is printed %d times over two ticks, want once:\n%s", n, text)
	}

	chClearHold(t, root)
	step.checkPass(ctx)
	if text := out.String(); !strings.Contains(text, "Combined check: passed (2 branches merged: g2/a, g2/b)") {
		t.Errorf("the tick after the hold cleared ran no combined check:\n%s", text)
	}
}

// Not parallel: it replaces combinedSleepWatch.
func TestCombinedHoldDefersRunMergeTickDuringDarkWake(t *testing.T) {
	clk := chInjectSleep(t)
	root := keepRepo(t, "true")
	// Published, g2 is watched by `mill run g2` until it lands.
	for _, id := range []string{"g2/a", "g2/b"} {
		if r := run(t, root, nil, "review", "approve", id); r.code != ExitOK {
			t.Fatalf("approve %s: %+v", id, r)
		}
	}
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	// Each merge wait of the run's watch hands its tick to the test and goes on once the
	// test has seen what the pass that tick started printed.
	ticks := make(chan int)
	proceed := make(chan struct{})
	n := 0
	merge := func(ctx context.Context, _ time.Duration) bool {
		n++
		select {
		case ticks <- n:
		case <-ctx.Done():
			return false
		}
		select {
		case <-proceed:
			return ctx.Err() == nil
		case <-ctx.Done():
			return false
		}
	}
	out := &syncBuffer{}
	env := Env{Stdout: out, Stderr: &syncBuffer{}, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		KeepWait: ktwIdle, MergeWait: merge, CIPollWait: ktwIdle, Now: cwrNewClock().now, RunWatch: true}
	ended := make(chan struct{})
	code := make(chan int, 1)
	go func() {
		defer close(ended)
		code <- Run(ctx, env, []string{"run", "g2"})
	}()
	end := testenv.End{What: "mill run returned", C: ended}
	checks := func() int {
		return strings.Count(out.String(), "Combined check: passed (2 branches merged: g2/a, g2/b)")
	}

	// Tick 1 checks; the machine then sleeps, so the pass of tick 2 comes on a dark wake.
	testenv.ReceiveUntil(t, "merge tick 1", ticks, end)
	testenv.EventuallyUntil(t, "the combined check of tick 1", func() bool { return checks() == 1 }, end)
	clk.sleep()
	testenv.SendUntil(t, "go on to tick 2", proceed, struct{}{}, end)
	testenv.ReceiveUntil(t, "merge tick 2", ticks, end)
	testenv.EventuallyUntil(t, "the dark wake deferral of tick 2", func() bool {
		return strings.Contains(out.String(), "combined check deferred: the machine slept")
	}, end)
	testenv.SendUntil(t, "go on to tick 3", proceed, struct{}{}, end)
	testenv.ReceiveUntil(t, "merge tick 3", ticks, end)
	testenv.EventuallyUntil(t, "the combined check of tick 3", func() bool { return checks() == 2 }, end)
	cancel()
	<-ended
	if c := <-code; c != ExitOK {
		t.Fatalf("mill run g2 = %d:\n%s", c, out.String())
	}
	text := out.String()
	if n := strings.Count(text, "combined check deferred: the machine slept"); n != 1 {
		t.Errorf("the dark wake deferral is printed %d times, want once:\n%s", n, text)
	}
	// Ticks 1 and 3 check; tick 2, on the dark wake, does not.
	if n := checks(); n != 2 {
		t.Errorf("combined checks = %d, want 2 (none on the dark wake):\n%s", n, text)
	}
	deferAt := strings.Index(text, "combined check deferred:")
	if first := strings.Index(text, "Combined check: passed"); first < 0 || deferAt < first ||
		!strings.Contains(text[deferAt:], "Combined check: passed") {
		t.Errorf("want a check, the deferral, then a check once awake:\n%s", text)
	}
}

// Not parallel: it replaces combinedSleepWatch.
func TestCombinedHoldMakesNoFetchForDeferredCheck(t *testing.T) {
	chInjectSleep(t)
	root := keepRepo(t, "true")
	// Any fetch fails now: the remote is gone.
	gitC(t, root, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing.git"))

	chHoldUnreachable(t, root)
	r := run(t, root, nil, "keep", "--combined")
	if r.code != ExitOK || strings.Contains(r.stderr, "fetch") {
		t.Fatalf("deferred keep --combined fetched: %+v", r)
	}
	if !strings.Contains(r.stdout, "combined check deferred: unreachable: origin cannot be reached\n") ||
		strings.Contains(r.stdout, "Combined check:") {
		t.Errorf("stdout = %q, want the deferral and no check", r.stdout)
	}

	chClearHold(t, root)
	if r := run(t, root, nil, "keep", "--combined"); r.code == ExitOK || !strings.Contains(r.stderr, "fetch origin") {
		t.Errorf("keep --combined once the hold cleared = %+v, want the fetch of the missing remote to fail", r)
	}
}
