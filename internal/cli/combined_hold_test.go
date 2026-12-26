package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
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
	if err := step.start(scheduler.NewAgentSlots(cfg.MaxParallel)); err != nil {
		t.Fatal(err)
	}
	ctx := testenv.HangContext(t)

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
func TestCombinedHoldDefersKeepWatchDuringDarkWake(t *testing.T) {
	clk := chInjectSleep(t)
	root := keepRepo(t, "true")
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	waits := 0
	wait := func(ctx context.Context, d time.Duration) bool {
		waits++
		switch waits {
		case 1:
			clk.sleep() // the next pass comes on a dark wake
		case 3:
			cancel()
		}
		return rwSleep(ctx)
	}
	r := cwrRun(t, ctx, root, wait, cwrNewClock().now, "keep", "--watch", "--interval", "10s")
	if r.code != ExitOK {
		t.Fatalf("keep --watch: %+v", r)
	}
	if waits != 3 {
		t.Fatalf("waits = %d, want 3 passes", waits)
	}
	if n := strings.Count(r.stdout, "combined check deferred: the machine slept"); n != 1 {
		t.Errorf("the dark wake deferral is printed %d times, want once:\n%s", n, r.stdout)
	}
	// Passes 1 and 3 check; pass 2, on the dark wake, does not.
	if n := strings.Count(r.stdout, "Combined check: passed (2 branches merged: g2/a, g2/b)"); n != 2 {
		t.Errorf("combined checks = %d, want 2 (none on the dark wake):\n%s", n, r.stdout)
	}
	deferAt := strings.Index(r.stdout, "combined check deferred:")
	if first := strings.Index(r.stdout, "Combined check: passed"); first < 0 || deferAt < first ||
		!strings.Contains(r.stdout[deferAt:], "Combined check: passed") {
		t.Errorf("want a check, the deferral, then a check once awake:\n%s", r.stdout)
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
