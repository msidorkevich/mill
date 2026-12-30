package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// tawFixture is a dashboard over a temporary store whose goal g1 (tasks a, b) belongs to the
// repository at root, with a clock reading now, a fake runner and a claim liveness check that
// reports the owners in dead as dead.
type tawFixture struct {
	s    *store.Store
	m    *Model
	f    *FakeRunner
	root string
	now  time.Time
	dead map[string]bool
	auto bool // what the repository's auto_watch says
	// showClosed is Options.ShowClosed of the dashboard open builds: a landed goal is listed only then.
	showClosed bool
}

func tawSetup(t *testing.T) *tawFixture {
	t.Helper()
	ctx := context.Background()
	fx := &tawFixture{root: t.TempDir(), now: clock, dead: map[string]bool{}, auto: true}
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{
		Now:        func() time.Time { return fx.now },
		ClaimAlive: func(c store.TaskClaim) (bool, error) { return !fx.dead[c.Owner], nil },
		Repo:       store.Repo{Root: fx.root},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	p := plan.Plan{Goal: "Auto", Tasks: []taskspec.Spec{spec("a"), spec("b")}}
	g, err := s.CreateGoal(ctx, p.Goal, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, p); err != nil {
		t.Fatal(err)
	}
	fx.s = s
	return fx
}

// open opens the dashboard at fx.now with g1 shown in Tasks.
func (fx *tawFixture) open(t *testing.T) *Model {
	t.Helper()
	opts := dashOptions(t, fx.s)
	fx.f = opts.Runner.(*FakeRunner)
	opts.Now = func() time.Time { return fx.now }
	opts.NeedsRefresh = 30 * time.Second
	opts.ShowClosed = fx.showClosed
	opts.AutoWatch = func(root string) (bool, error) {
		if root != fx.root {
			return false, fmt.Errorf("auto_watch asked for %s, want %s", root, fx.root)
		}
		return fx.auto, nil
	}
	fx.m = New(opts)
	fx.m.Update(tea.WindowSizeMsg{Width: 240, Height: 50})
	asyncTick(fx.m, fx.now)
	if fx.m.tasks.goal != "g1" {
		t.Fatalf("Tasks shows %q, want g1:\n%s", fx.m.tasks.goal, screen(fx.m))
	}
	return fx.m
}

// tick advances the clock by d and delivers a tick; past NeedsRefresh it re-reads the watches.
func (fx *tawFixture) tick(d time.Duration) {
	fx.now = fx.now.Add(d)
	asyncTick(fx.m, fx.now)
}

// starts returns the StartDetached calls so far.
func (fx *tawFixture) starts() []FakeCall {
	var out []FakeCall
	for _, c := range fx.f.Calls() {
		if c.Method == "StartDetached" {
			out = append(out, c)
		}
	}
	return out
}

func (fx *tawFixture) wantStarts(t *testing.T, n int) {
	t.Helper()
	if got := fx.starts(); len(got) != n {
		t.Fatalf("StartDetached calls = %+v, want %d", got, n)
	}
}

// watch records a watch of goal ("" = every goal of the repository) held by owner with pid.
func (fx *tawFixture) watch(t *testing.T, owner string, pid int, goal string) int64 {
	t.Helper()
	c := store.Claimer{Owner: owner, PID: pid, Command: "keep", Executable: "mill"}
	id, err := fx.s.StartKeeperWatch(context.Background(), c, fx.root, goal, fx.now)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// statusLine returns the line above the key hints.
func statusLine(m *Model) string {
	lines := dashLines(m)
	if len(lines) < 2 {
		return ""
	}
	return lines[len(lines)-2]
}

func TestDashboardStartsRunForPublishedWork(t *testing.T) {
	t.Parallel()
	fx := tawSetup(t)
	storetest.SetStatus(t, fx.s, "g1/a", store.TaskPublished)
	m := fx.open(t)
	fx.wantStarts(t, 1)
	c := fx.starts()[0]
	if !slices.Equal(c.Args, []string{"run"}) || c.Dir != fx.root {
		t.Errorf("started %q in %q, want [run] in %q", c.Args, c.Dir, fx.root)
	}
	if dir, base := filepath.Split(c.LogPath); filepath.Clean(dir) != filepath.Join(fx.root, ".mill", "runs") ||
		!strings.HasPrefix(base, "run-auto-") || !strings.HasSuffix(base, ".log") {
		t.Errorf("log = %q, want .mill/runs/run-auto-<timestamp>.log in %s", c.LogPath, fx.root)
	}
	want := fmt.Sprintf("started mill run for %s (pid %d)", filepath.Base(fx.root), FakeDetachedPID)
	if s := statusLine(m); s != want {
		t.Errorf("status line = %q, want %q", s, want)
	}
	// Not holding the lock yet, within the grace: the run is starting, so nothing starts again.
	fx.tick(31 * time.Second)
	fx.wantStarts(t, 1)
}

func TestDashboardStartsNothingWhileRunHoldsLock(t *testing.T) {
	t.Parallel()
	fx := tawSetup(t)
	storetest.SetStatus(t, fx.s, "g1/a", store.TaskPublished)
	holdRunLock(t, fx, runlock.Scope{})
	fx.open(t)
	fx.tick(31 * time.Second)
	fx.tick(10 * time.Minute)
	fx.wantStarts(t, 0)
}

func TestAutoWatchStartsVerifiedGoalsRun(t *testing.T) {
	t.Parallel()
	fx := tawSetup(t)
	storetest.SetStatus(t, fx.s, "g1/a", store.TaskVerified)
	fx.open(t)
	fx.wantStarts(t, 1)
}

func TestAutoWatchStartsNothingWithoutPublishedOrVerifiedTasks(t *testing.T) {
	t.Parallel()
	for _, status := range []string{store.TaskPending, store.TaskRunning, store.TaskBlocked} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			fx := tawSetup(t)
			storetest.SetStatus(t, fx.s, "g1/a", status)
			fx.open(t)
			fx.tick(31 * time.Second)
			fx.wantStarts(t, 0)
		})
	}
	t.Run("landed goal", func(t *testing.T) {
		t.Parallel()
		fx := tawSetup(t)
		storetest.SetStatus(t, fx.s, "g1/a", store.TaskLanded)
		storetest.SetStatus(t, fx.s, "g1/b", store.TaskLanded)
		if err := fx.s.SetGoalStatus(context.Background(), "g1", store.GoalLanded, ""); err != nil {
			t.Fatal(err)
		}
		// The landed goal is listed only with ShowClosed; the check is that it starts nothing.
		fx.showClosed = true
		fx.open(t)
		fx.tick(31 * time.Second)
		fx.wantStarts(t, 0)
	})
}

func TestAutoWatchBacksOffWhenStartedRunExitsWithoutTakingLock(t *testing.T) {
	t.Parallel()
	fx := tawSetup(t)
	storetest.SetStatus(t, fx.s, "g1/a", store.TaskPublished)
	m := fx.open(t)
	fx.wantStarts(t, 1)
	fx.tick(autoWatchGrace) // the run never took the lock: it failed
	fx.wantStarts(t, 1)
	press(m, "tab") // focus Tasks: the keeper line is there either way
	if l := tklLine(m); !strings.Contains(l, "mill run (pid") || !strings.Contains(l, "without taking the run lock") {
		t.Errorf("keeper line = %q, want the failure naming mill run:\n%s", l, screen(m))
	}
	fx.tick(autoWatchBackoff - 5*time.Second)
	fx.wantStarts(t, 1)
	fx.tick(35 * time.Second) // past the 1m backoff
	fx.wantStarts(t, 2)
}

func TestAutoWatchBacksOffWhenAdoptedRunReleasesLockWithGoalsUnlanded(t *testing.T) {
	t.Parallel()
	fx := tawSetup(t)
	storetest.SetStatus(t, fx.s, "g1/a", store.TaskPublished)
	m := fx.open(t)
	fx.wantStarts(t, 1)
	st := m.autos[fx.root]
	// The started run took the lock: adopted.
	st.pid = os.Getpid()
	lock := holdRunLock(t, fx, runlock.Scope{})
	fx.tick(31 * time.Second)
	if !st.recorded || st.pid == 0 {
		t.Fatalf("started run not adopted while holding the lock: %+v", st)
	}
	fx.wantStarts(t, 1)
	// It released the lock with the goal unlanded: a failure, with backoff.
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	fx.tick(31 * time.Second)
	fx.wantStarts(t, 1)
	if !strings.Contains(st.err, "mill run (pid") || !strings.Contains(st.err, "released the run lock") {
		t.Errorf("failure = %q, want it to name mill run and the released lock", st.err)
	}
	fx.tick(autoWatchBackoff)
	fx.wantStarts(t, 2)
}

func TestAutoWatchStartsNewRunAfterAdoptedRunLandsEverything(t *testing.T) {
	t.Parallel()
	fx := tawSetup(t)
	storetest.SetStatus(t, fx.s, "g1/a", store.TaskPublished)
	m := fx.open(t)
	fx.wantStarts(t, 1)
	st := m.autos[fx.root]
	st.pid = os.Getpid()
	lock := holdRunLock(t, fx, runlock.Scope{})
	fx.tick(31 * time.Second)
	if !st.recorded {
		t.Fatalf("started run not adopted while holding the lock: %+v", st)
	}
	// The run lands the published work and releases the lock: nothing is left unlanded.
	storetest.SetStatus(t, fx.s, "g1/a", store.TaskLanded)
	fx.tick(31 * time.Second)
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	fx.tick(31 * time.Second)
	if st.err != "" || st.pid != 0 {
		t.Fatalf("run that released the lock with nothing unlanded: %+v, want forgotten with no failure", st)
	}
	// New published work: a new run starts at once.
	storetest.SetStatus(t, fx.s, "g1/b", store.TaskPublished)
	fx.tick(31 * time.Second)
	fx.wantStarts(t, 2)
	if st.err != "" {
		t.Errorf("failure = %q, want none", st.err)
	}
	press(m, "tab")
	if l := tklLine(m); strings.Contains(l, "failed") {
		t.Errorf("keeper line = %q, want no failure line", l)
	}
}

func TestAutoWatchStartFailureNamesMillRun(t *testing.T) {
	t.Parallel()
	fx := tawSetup(t)
	storetest.SetStatus(t, fx.s, "g1/a", store.TaskPublished)
	opts := dashOptions(t, fx.s)
	opts.Runner.(*FakeRunner).Script(FakeResult{StartErr: fmt.Errorf("boom")}, "run")
	fx.f = opts.Runner.(*FakeRunner)
	opts.Now = func() time.Time { return fx.now }
	opts.AutoWatch = func(string) (bool, error) { return true, nil }
	fx.m = New(opts)
	fx.m.Update(tea.WindowSizeMsg{Width: 240, Height: 50})
	asyncTick(fx.m, fx.now)
	if s := statusLine(fx.m); !strings.Contains(s, "could not start mill run: boom") {
		t.Errorf("status line = %q, want could not start mill run", s)
	}
	fx.wantStarts(t, 1)
}

func TestAutoWatchBackoffDoublesUpToFifteenMinutes(t *testing.T) {
	t.Parallel()
	var got []time.Duration
	for n := 1; n <= 6; n++ {
		got = append(got, autoWatchWait(n))
	}
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute}
	if !slices.Equal(got, want) {
		t.Errorf("backoffs = %v, want %v", got, want)
	}
}

func TestAutoWatchOffStartsNothingAndKeepsTheWarningAndK(t *testing.T) {
	t.Parallel()
	fx := tawSetup(t)
	fx.auto = false
	storetest.SetStatus(t, fx.s, "g1/a", store.TaskPublished)
	m := fx.open(t)
	fx.tick(31 * time.Second)
	fx.wantStarts(t, 0)
	press(m, "tab")
	if l := tklLine(m); !strings.Contains(l, "⚠ keeper: no watch running") || !strings.Contains(l, "press k") {
		t.Errorf("keeper line = %q, want the no-watch warning:\n%s", l, screen(m))
	}
	fx.f.Script(FakeResult{Running: true}, "keep", "g1", "--watch")
	press(m, "k")
	calls := fx.f.Calls()
	if len(calls) != 1 || calls[0].Method != "Start" || !slices.Equal(calls[0].Args, []string{"keep", "g1", "--watch"}) {
		t.Errorf("k ran %+v, want one Start of keep g1 --watch", calls)
	}
}
