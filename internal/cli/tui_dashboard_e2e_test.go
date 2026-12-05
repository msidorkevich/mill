package cli

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// dashE2EEnv is the Env of the dashboard tests: mill commands poll in milliseconds.
func dashE2EEnv(t *testing.T, root string) Env {
	t.Helper()
	return Env{Dir: root, Home: t.TempDir(), Getenv: fakeGetenv(nil),
		SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll}
}

// dashE2EManualPublish sets publish = "manual" in root's config, so verified tasks wait for an
// approval in Needs you.
func dashE2EManualPublish(t *testing.T, root string) {
	t.Helper()
	path := project.PathsAt(root).Config
	cfg, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append([]byte("publish = \"manual\"\n"), cfg...), 0o644); err != nil {
		t.Fatal(err)
	}
}

// dashE2EVerify plans, approves and runs g1 outside the dashboard (as another process
// would), leaving both tasks verified in the store.
func dashE2EVerify(t *testing.T, env Env) {
	t.Helper()
	for _, args := range [][]string{{"plan", "greet the user"}, {"plan", "approve", "g1"}, {"run", "g1"}} {
		var out, errb strings.Builder
		e := env
		e.Stdout, e.Stderr = &out, &errb
		if code := Run(context.Background(), e, args); code != ExitOK {
			t.Fatalf("mill %s exited %d:\n%s%s", strings.Join(args, " "), code, out.String(), errb.String())
		}
	}
}

// dashE2EIdle feeds the dashboard messages for n messages (poll ticks and refreshes), or fails at the deadline.
func dashE2EIdle(t *testing.T, d *tuiDriver, n int) {
	t.Helper()
	deadline := time.NewTimer(tuiDeadline)
	defer deadline.Stop()
	for i := 0; i < n; i++ {
		select {
		case msg := <-d.msgs:
			d.send(msg)
		case <-deadline.C:
			t.Fatalf("the idle dashboard stopped ticking after %d messages", i)
		}
	}
}

func TestDashboardHoldsNeitherRunLockNorClaimWhileIdle(t *testing.T) {
	t.Parallel()
	root := tuiRepo(t, "exec")
	env := dashE2EEnv(t, root)
	d := newTUIDriver(t, env)
	planAndApproveViaTUI(t, d)
	dashE2EIdle(t, d, 10)

	// The run lock is free: another process-equivalent takes it, and releases it.
	lock, err := runlock.Acquire(project.PathsAt(root).RunLock)
	if err != nil {
		t.Fatalf("the idle dashboard holds the run lock: %v", err)
	}
	// With the lock held and the dashboard still ticking, a claim can be taken.
	s := openStore(t, root)
	ctx := context.Background()
	c := store.NewClaimer("dashboard idle test")
	if err := s.ClaimTasks(ctx, c, []string{"g1/lib"}); err != nil {
		t.Fatalf("the idle dashboard blocks claiming g1/lib: %v", err)
	}
	dashE2EIdle(t, d, 10)
	if err := s.ReleaseClaims(ctx, c, []string{"g1/lib"}); err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}

	// A command needing the lock succeeds while the dashboard keeps ticking.
	e := env
	var out, errb strings.Builder
	e.Stdout, e.Stderr = &out, &errb
	if code := Run(ctx, e, []string{"run", "g1"}); code != ExitOK {
		t.Fatalf("mill run g1 with the dashboard idle exited %d:\n%s%s", code, out.String(), errb.String())
	}
}

func TestDashboardShowsTaskVerifiedThroughStoreInNeedsYou(t *testing.T) {
	t.Parallel()
	root := tuiRepo(t, "exec")
	dashE2EManualPublish(t, root)
	env := dashE2EEnv(t, root)
	d := newTUIDriver(t, env)
	d.waitFor("the empty Needs you pane", func(s string) bool { return strings.Contains(s, "nothing needs you") })

	dashE2EVerify(t, env)

	// The next ticks show both verified tasks in Needs you and mark the goal.
	screen := d.waitFor("verified tasks in Needs you and the goal marked", func(s string) bool {
		return strings.Contains(s, " Needs you (2)") && strings.Contains(s, "g1/lib") &&
			dashE2EGoalMarked(s)
	})
	if !dashE2EGoalMarked(screen) {
		t.Fatalf("goal g1 lacks the needs mark:\n%s", screen)
	}
}

// dashE2EGoalMarked reports whether the g1 row of the Goals pane carries the needs mark.
func dashE2EGoalMarked(screen string) bool {
	for _, l := range strings.Split(screen, "\n") {
		if i := strings.Index(l, "g1    "); i >= 0 && strings.Contains(l[i:], "[") && strings.Contains(l[i:], " ! ") {
			return true
		}
	}
	return false
}

func TestDashboardApproveFromNeedsYouRunsReviewApproveAndDropsItem(t *testing.T) {
	t.Parallel()
	root := tuiRepo(t, "exec")
	dashE2EManualPublish(t, root)
	env := dashE2EEnv(t, root)
	d := newTUIDriver(t, env)
	dashE2EVerify(t, env)
	d.waitFor("both verified tasks in Needs you", func(s string) bool { return strings.Contains(s, " Needs you (2)") })

	// Focus the Needs you pane (Goals, Tasks, Needs you), select g1/lib (listed second) and approve it.
	d.press(tea.KeyTab)
	d.press(tea.KeyTab)
	d.press(tea.KeyDown)
	d.waitFor("g1/lib selected in Needs you", func(s string) bool { return strings.Contains(s, "> g1/lib") })
	d.keys("a")
	d.waitSuccess("review approve g1/lib")

	tk, err := openStore(t, root).GetTask(context.Background(), "g1/lib")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskPublished {
		t.Fatalf("g1/lib = %s, want published by the approval", tk.Status)
	}
	// Once published the "review and approve" item is gone; the pane now asks to merge it.
	const approveItem = "g1/lib — approve for publishing"
	screen := d.waitFor("the approve item of g1/lib to leave Needs you", func(s string) bool {
		return !strings.Contains(s, approveItem) && strings.Contains(s, "review and merge g1/lib first")
	})
	if !strings.Contains(screen, "g1/app — approve for publishing") {
		t.Fatalf("the approve item of g1/app left Needs you too:\n%s", screen)
	}
}
