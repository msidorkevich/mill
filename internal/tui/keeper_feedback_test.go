package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// tkfOpen opens the dashboard over tawSetup's store with auto watches off.
func tkfOpen(t *testing.T) *tawFixture {
	t.Helper()
	fx := tawSetup(t)
	fx.auto = false
	fx.open(t)
	return fx
}

// tkfPressK presses k on g1 with the fake runner's start of `mill run g1` running.
func tkfPressK(t *testing.T) *tawFixture {
	t.Helper()
	fx := tkfOpen(t)
	fx.f.Script(FakeResult{Running: true}, "run", "g1")
	press(fx.m, "k")
	return fx
}

// tkfHold takes the run lock of the repository at root for sc until the test ends.
func tkfHold(t *testing.T, root string, sc runlock.Scope) {
	t.Helper()
	path := project.PathsAt(root).RunLock
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := runlock.AcquireScoped(path, sc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	})
}

func TestKeepKeySaysTheRunStarted(t *testing.T) {
	t.Parallel()
	fx := tkfPressK(t)
	want := "started mill run g1; press k again to interrupt it; log " + filepath.Join(".mill", "runs", "g1-run.log")
	if s := statusLine(fx.m); s != want {
		t.Errorf("status line = %q, want %q", s, want)
	}
}

func TestKeepKeyRunLogsUnderMillRunsAndStaysInterruptible(t *testing.T) {
	t.Parallel()
	fx := tkfOpen(t)
	fx.f.Script(FakeResult{Stdout: "g1: picking tasks\n", Running: true}, "run", "g1")
	press(fx.m, "k")
	log := filepath.Join(fx.root, ".mill", "runs", "g1-run.log")
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("k wrote no run log: %v", err)
	}
	if !strings.Contains(string(b), "g1: picking tasks") {
		t.Errorf("run log %s = %q, want the run's output", log, b)
	}
	press(fx.m, "k")
	if n := fx.f.Procs()[0].Interrupts(); n != 1 {
		t.Errorf("interrupts after the second k = %d, want 1", n)
	}
}

func TestKeepKeyStartsNothingWhileARunHoldsTheLock(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		sc     runlock.Scope
		holder string
		want   string
		keys   []string
	}{
		"every goal":                  {runlock.Scope{}, "mill run", "already runs g1", []string{"k"}},
		"same goal":                   {runlock.Scope{Goal: "g1"}, "mill run g1", "already runs g1", []string{"k"}},
		"another goal":                {runlock.Scope{Goal: "g99"}, "mill run g99", "holds the run lock and runs only g99: g1 starts when it ends", []string{"k"}},
		"another goal, in Tasks pane": {runlock.Scope{Goal: "g99"}, "mill run g99", "holds the run lock and runs only g99: g1 starts when it ends", []string{"tab", "k"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fx := tkfOpen(t)
			tkfHold(t, fx.root, tc.sc)
			press(fx.m, tc.keys...)
			if calls := fx.f.Calls(); len(calls) != 0 {
				t.Errorf("k started %+v, want nothing", calls)
			}
			want := fmt.Sprintf("%s (pid %d) ", tc.holder, os.Getpid())
			if s := statusLine(fx.m); !strings.HasPrefix(s, want) || !strings.Contains(s, tc.want) {
				t.Errorf("status line = %q, want it to start with %q and say %q", s, want, tc.want)
			}
		})
	}
}

func TestKeepKeyStartsNothingWhileATaskHoldsTheLock(t *testing.T) {
	t.Parallel()
	fx := tkfOpen(t)
	tkfHold(t, fx.root, runlock.Scope{Task: "g1/b"})
	press(fx.m, "k")
	if calls := fx.f.Calls(); len(calls) != 0 {
		t.Errorf("k started %+v, want nothing", calls)
	}
	if s := statusLine(fx.m); !strings.Contains(s, "mill task run g1/b") || !strings.Contains(s, "runs only g1/b") {
		t.Errorf("status line = %q, want it to say the task run holds the lock", s)
	}
}

func TestKeepKeyInterruptsItsRunWhileARunHoldsTheLock(t *testing.T) {
	t.Parallel()
	fx := tkfPressK(t)
	tkfHold(t, fx.root, runlock.Scope{Goal: "g99"})
	press(fx.m, "k")
	if n := fx.f.Procs()[0].Interrupts(); n != 1 {
		t.Errorf("interrupts = %d, want 1", n)
	}
}

func TestKeepKeyStartsNothingWhenTheLockCannotBeRead(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads a file without permissions")
	}
	fx := tkfOpen(t)
	path := project.PathsAt(fx.root).RunLock
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o000); err != nil {
		t.Fatal(err)
	}
	press(fx.m, "k")
	if calls := fx.f.Calls(); len(calls) != 0 {
		t.Errorf("k started %+v, want nothing", calls)
	}
	if s := actStatus(fx.m); !strings.Contains(s, "run goal g1: cannot tell whether mill run holds the run lock") {
		t.Errorf("status line = %q, want it to say that the lock cannot be read", s)
	}
}

func TestKeeperLineNamesARunOfAnotherGoalInTheStartRepository(t *testing.T) {
	t.Parallel()
	fx := tklSetup(t) // its goals have no recorded repository: they belong to the start one
	fx.tklPublish(t, "g1/a")
	m := fx.tklOpen(t, nil)
	tklWant(t, m, "no watch running")
	c := store.Claimer{Owner: "r", PID: 77, Command: "run", Executable: "mill"}
	if _, err := fx.s.StartKeeperWatch(context.Background(), c, m.opts.Paths.Root, "g2", fx.now); err != nil {
		t.Fatal(err)
	}
	fx.tklTick(time.Second)
	tklWant(t, m, "keeper: mill run (pid 77) is watching")
}

func TestNeedsPaneShowsInformationalItemWithoutKeyOrCommand(t *testing.T) {
	t.Parallel()
	what := "2 tasks wait; the running mill run (pid 7) covers this goal"
	r := tkkNeeds(t, tuiReposStore(t), needs.Item{Kind: needs.KindRunCovers, GoalID: "g2", What: what, Info: true})
	lines := dashLines(r.m)
	i := dashLineWith(lines, "g2 — "+what)
	if i < 0 {
		t.Fatalf("the Needs pane lacks the item:\n%s", screen(r.m))
	}
	if strings.Contains(lines[i], "[") {
		t.Errorf("row = %q, want no key", lines[i])
	}
	press(r.m, "enter")
	if n := r.m.cmds.entries[len(r.m.cmds.entries)-1].note; n != "g2 — "+what {
		t.Errorf("enter noted %q, want the item without a command", n)
	}
}
