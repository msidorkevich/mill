package tui

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// kolSetup is tawSetup's store with g1/a published and auto watches off; the dashboard is not
// open yet.
func kolSetup(t *testing.T) *tawFixture {
	t.Helper()
	fx := tawSetup(t)
	fx.auto = false
	storetest.SetStatus(t, fx.s, "g1/a", store.TaskPublished)
	return fx
}

// kolStoppedWatch records a watch of g1 by command, held by owner with pid, that was stopped
// at stop and whose last pass ended at passEnd.
func kolStoppedWatch(t *testing.T, fx *tawFixture, command, owner string, pid int, stop, passEnd time.Time) {
	t.Helper()
	ctx := context.Background()
	c := store.Claimer{Owner: owner, PID: pid, Command: command, Executable: "mill"}
	id, err := fx.s.StartKeeperWatch(ctx, c, fx.root, "g1", fx.now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.s.StopKeeperWatch(ctx, id, stop, "test stop"); err != nil {
		t.Fatal(err)
	}
	if err := fx.s.KeeperPassStarted(ctx, id, passEnd.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := fx.s.KeeperPassEnded(ctx, id, passEnd, []string{"checked merges"}, "", fx.now.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
}

// kolLine returns g1's keeper line on the open dashboard. It matches "keeper: ": the run line
// names the temporary repository, whose path may hold the test's name.
func kolLine(fx *tawFixture) string {
	lines := dashLines(fx.m)
	if i := dashLineWith(lines, "keeper: "); i >= 0 {
		return lines[i]
	}
	return ""
}

func TestKeeperOwnerLiveStoppedWatchThatPassedAfterStopIsWatching(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		command, want string
	}{
		"keep watch": {"keep", "keeper: checked merges 1m ago, next pass in 4m"},
		"run watch":  {"run", "keeper: mill run (pid 77) is watching; last check 1m ago, next check in 4m"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fx := kolSetup(t)
			kolStoppedWatch(t, fx, tc.command, "w", 77, fx.now.Add(-10*time.Minute), fx.now.Add(-time.Minute))
			fx.open(t)
			line := kolLine(fx)
			if !strings.Contains(line, tc.want) || strings.Contains(line, "press k") || strings.Contains(line, "⚠") {
				t.Errorf("keeper line = %q, want %q without a warning:\n%s", line, tc.want, screen(fx.m))
			}
		})
	}
}

func TestKeeperOwnerLiveStoppedWatchWithoutPassAfterStopOrOwnerIsNotWatching(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		passEnd time.Duration // before now
		dead    bool
	}{
		"passed before the stop": {passEnd: 20 * time.Minute},
		"owner dead":             {passEnd: time.Minute, dead: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fx := kolSetup(t)
			fx.dead["w"] = tc.dead
			kolStoppedWatch(t, fx, "keep", "w", 77, fx.now.Add(-10*time.Minute), fx.now.Add(-tc.passEnd))
			fx.open(t)
			if line := kolLine(fx); !strings.Contains(line, "⚠ keeper: no watch running") || !strings.Contains(line, "press k to start one") {
				t.Errorf("keeper line = %q, want the no-watch warning:\n%s", line, screen(fx.m))
			}
		})
	}
}

func TestKeeperOwnerLiveRunLockOfTheGoalIsWatching(t *testing.T) {
	t.Parallel()
	for name, sc := range map[string]runlock.Scope{
		"every goal":         {},
		"the goal":           {Goal: "g1"},
		"joined to its goal": {Goal: "g99", Joined: []string{"g1"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fx := kolSetup(t)
			tkfHold(t, fx.root, sc)
			fx.open(t)
			want := fmt.Sprintf("keeper: mill run (pid %d) is watching", os.Getpid())
			if line := kolLine(fx); !strings.Contains(line, want) || strings.Contains(line, "press k") {
				t.Errorf("keeper line = %q, want %q without press k:\n%s", line, want, screen(fx.m))
			}
			press(fx.m, "k")
			if calls := fx.f.Calls(); len(calls) != 0 {
				t.Errorf("k started %+v, want nothing", calls)
			}
			if s := statusLine(fx.m); !strings.Contains(s, "already keeps g1") {
				t.Errorf("status line = %q, want it to say the run already keeps g1", s)
			}
		})
	}
}

func TestKeeperOwnerLiveNoOwnerStillOffersK(t *testing.T) {
	t.Parallel()
	fx := kolSetup(t)
	tkfHold(t, fx.root, runlock.Scope{Task: "g1/b"}) // a task-limited run keeps no goal
	fx.open(t)
	if line := kolLine(fx); !strings.Contains(line, "⚠ keeper: no watch running") || !strings.Contains(line, "press k to start one") {
		t.Errorf("keeper line = %q, want the no-watch warning:\n%s", line, screen(fx.m))
	}
}
