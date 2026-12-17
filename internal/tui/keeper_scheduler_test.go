package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

func TestKeeperLineShowsRunningScheduler(t *testing.T) {
	t.Parallel()
	now := clock
	published := map[string][]goalTask{"g1": {{Task: store.Task{ID: "g1/a", Status: store.TaskPublished}}}}
	run := func(goal string, live bool) store.KeeperWatch {
		return store.KeeperWatch{ID: 1, RepoRoot: "/repo", GoalID: goal, Command: "run", PID: 77, Live: live,
			StartedAt: now.Add(-time.Hour), PassEndedAt: now.Add(-3 * time.Minute), NextPassAt: now.Add(2 * time.Minute)}
	}
	snap := func(ws ...store.KeeperWatch) snapshot { return snapshot{Tasks: published, Keeper: ws} }

	line, warn, shown := keeperLine(snap(run("", true)), "g1", "/repo", now)
	if want := "keeper: mill run (pid 77) is watching; last check 3m ago, next check in 2m"; line != want || warn || !shown {
		t.Errorf("line = %q (warn %v, shown %v), want %q without warning", line, warn, shown, want)
	}
	// Before its first merge check the scheduler is still the watcher, with no times.
	fresh := store.KeeperWatch{RepoRoot: "/repo", Command: "run", PID: 77, Live: true, StartedAt: now}
	line, warn, _ = keeperLine(snap(fresh), "g1", "/repo", now)
	if want := "keeper: mill run (pid 77) is watching"; line != want || warn {
		t.Errorf("line = %q (warn %v), want %q", line, warn, want)
	}
	// A scheduler of the goal covers it, even beside an older stopped watch.
	old := store.KeeperWatch{ID: 2, RepoRoot: "/repo", GoalID: "g1", Command: "keep", PID: 5, PassEndedAt: now.Add(-2 * time.Hour)}
	line, warn, _ = keeperLine(snap(old, run("g1", true)), "g1", "/repo", now)
	if !strings.Contains(line, "mill run (pid 77) is watching") || warn {
		t.Errorf("goal-scoped scheduler: line = %q (warn %v), want it named as the watcher", line, warn)
	}
	// So does a scheduler started for another goal: its merge tick keeps every goal.
	line, warn, _ = keeperLine(snap(old, run("g2", true)), "g1", "/repo", now)
	if !strings.Contains(line, "mill run (pid 77) is watching") || warn {
		t.Errorf("scheduler of another goal: line = %q (warn %v), want it named as the watcher", line, warn)
	}
	other := run("", true)
	other.RepoRoot = "/other"
	for name, ws := range map[string][]store.KeeperWatch{
		"other repository": {other},
		"dead process":     {run("", false)},
		"none":             nil,
	} {
		line, warn, _ = keeperLine(snap(ws...), "g1", "/repo", now)
		if !warn || !strings.Contains(line, "no watch running") || !strings.Contains(line, "press k to start one") {
			t.Errorf("%s: line = %q (warn %v), want the no-watch warning", name, line, warn)
		}
	}
}
