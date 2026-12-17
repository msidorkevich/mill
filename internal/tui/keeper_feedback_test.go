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

// tkfPressK presses k on g1 and records the started process's watch, whose id it returns.
func tkfPressK(t *testing.T) (*tawFixture, int64) {
	t.Helper()
	fx := tkfOpen(t)
	fx.f.Script(FakeResult{Running: true}, "keep", "g1", "--watch")
	press(fx.m, "k")
	return fx, fx.watch(t, "k", 4343, "g1")
}

// tkfEndPass records that a pass of watch id ended now and refreshes the dashboard.
func tkfEndPass(t *testing.T, fx *tawFixture, id int64, passErr string, actions ...string) {
	t.Helper()
	if err := fx.s.KeeperPassEnded(context.Background(), id, fx.now, actions, passErr, fx.now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	fx.tick(time.Second)
}

// tkfWantPasses fails unless want are the pass reports of g1 in the output panel, with the
// last one on the screen.
func tkfWantPasses(t *testing.T, m *Model, want ...string) {
	t.Helper()
	var got []string
	for _, e := range m.cmds.entries {
		if e.proc == nil && strings.Contains(e.note, "keep g1: ") {
			got = append(got, e.note)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("pass lines = %q, want %q", got, want)
	}
	if v := screen(m); len(want) > 0 && !strings.Contains(v, want[len(want)-1]) {
		t.Errorf("the screen lacks %q:\n%s", want[len(want)-1], v)
	}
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

func TestKeepKeySaysTheWatchStarted(t *testing.T) {
	t.Parallel()
	fx, _ := tkfPressK(t)
	want := "started a keeper watch of g1; the output panel shows what each pass did"
	if s := statusLine(fx.m); s != want {
		t.Errorf("status line = %q, want %q", s, want)
	}
}

func TestKeeperPassIsReportedOnceWithWhatItDid(t *testing.T) {
	t.Parallel()
	fx, id := tkfPressK(t)
	fx.tick(time.Second)
	tkfWantPasses(t, fx.m) // no pass ended yet
	first := "keep g1: restacked 1, re-published 1, re-ran CI 1"
	tkfEndPass(t, fx, id, "", "checked merges", "polled CI", "restacked 1", "re-published 1", "re-ran CI 1")
	tkfWantPasses(t, fx.m, first)
	fx.tick(time.Second)
	fx.tick(31 * time.Second) // reads the watches again
	tkfWantPasses(t, fx.m, first)
	tkfEndPass(t, fx, id, "", "checked merges", "polled CI", "combined check passed")
	fx.tick(31 * time.Second)
	tkfWantPasses(t, fx.m, first, "keep g1: nothing to do")
	tkfEndPass(t, fx, id, "fetch origin:\ntimeout", "checked merges")
	fx.tick(31 * time.Second)
	tkfWantPasses(t, fx.m, first, "keep g1: nothing to do", "✗ keep g1: the pass failed: fetch origin: timeout")
}

func TestKeeperPassOfAWatchStartedElsewhereIsNotReported(t *testing.T) {
	t.Parallel()
	fx := tkfOpen(t)
	tkfEndPass(t, fx, fx.watch(t, "terminal", 99, "g1"), "", "restacked 1")
	tkfWantPasses(t, fx.m)
}

func TestKeepKeyStartsNoWatchWhileARunHoldsTheLock(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		sc     runlock.Scope
		holder string
		keys   []string
	}{
		"every goal":                  {runlock.Scope{}, "mill run", []string{"k"}},
		"same goal":                   {runlock.Scope{Goal: "g1"}, "mill run g1", []string{"k"}},
		"another goal":                {runlock.Scope{Goal: "g99"}, "mill run g99", []string{"k"}},
		"another goal, in Tasks pane": {runlock.Scope{Goal: "g99"}, "mill run g99", []string{"tab", "k"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fx := tkfOpen(t)
			tkfHold(t, fx.root, tc.sc)
			press(fx.m, tc.keys...)
			if calls := fx.f.Calls(); len(calls) != 0 {
				t.Errorf("k started %+v, want nothing", calls)
			}
			want := fmt.Sprintf("%s (pid %d) already keeps g1: it watches every goal of the repository, so no second watch was started", tc.holder, os.Getpid())
			if s := statusLine(fx.m); s != want {
				t.Errorf("status line = %q, want %q", s, want)
			}
		})
	}
}

func TestKeepKeyStartsWatchWhileATaskHoldsTheLock(t *testing.T) {
	t.Parallel()
	fx := tkfOpen(t)
	tkfHold(t, fx.root, runlock.Scope{Task: "g1/b"})
	press(fx.m, "k")
	if got, want := lastStart(t, fx.f), []string{"keep", "g1", "--watch"}; !slices.Equal(got, want) {
		t.Errorf("k started %q, want %q", got, want)
	}
}

func TestKeepKeyStopsItsWatchWhileARunHoldsTheLock(t *testing.T) {
	t.Parallel()
	fx, _ := tkfPressK(t)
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
	if s := actStatus(fx.m); !strings.Contains(s, "keep watch g1: cannot tell whether mill run holds the run lock") {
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
