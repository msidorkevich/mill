package needs

import (
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func interruptedFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.status("g1/a", store.TaskRunning)
	f.status("g1/a", store.TaskVerified)
	f.publish("g1/a", "main", "")
	return f
}

func noWatchOpts(d *DeadRun) Options {
	return Options{DeadRun: d, Watch: func(string) (store.KeeperWatch, bool) { return store.KeeperWatch{}, false }}
}

func kindItems(items []Item, kind string) []Item {
	var out []Item
	for _, it := range items {
		if it.Kind == kind {
			out = append(out, it)
		}
	}
	return out
}

func TestRunInterruptedReplacesNoWatchForPublishedGoal(t *testing.T) {
	t.Parallel()
	f := interruptedFixture(t)
	got := deadItems(f, noWatchOpts(deadRun([]string{"g1"})))
	stopped := kindItems(got, KindRunStopped)
	if len(stopped) != 1 || stopped[0].What != "run of g1 was interrupted at 2026-03-04 05:06 UTC (pid 77)" ||
		stopped[0].Command != "mill run g1" {
		t.Fatalf("run-stopped items = %+v, want one interrupted item with command mill run g1", stopped)
	}
	if nw := kindItems(got, KindNoWatch); len(nw) != 0 {
		t.Fatalf("no-watch items = %+v, want none while the run is interrupted", nw)
	}
}

func TestRunInterruptedNamesWaitingTasks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"}, []string{"c"})
	got := kindItems(deadItems(f, noWatchOpts(deadRun([]string{"g1"}))), KindRunStopped)
	want := "run of g1 was interrupted at 2026-03-04 05:06 UTC (pid 77); 3 tasks wait for a run"
	if len(got) != 1 || got[0].What != want {
		t.Fatalf("run-stopped items = %+v, want What %q", got, want)
	}
}

func TestRunInterruptedAbsentWhenGoalNotCoveredOrRunLive(t *testing.T) {
	t.Parallel()
	f := interruptedFixture(t)
	if got := deadItems(f, noWatchOpts(deadRun([]string{"g2"}))); len(kindItems(got, KindRunStopped)) != 0 ||
		len(kindItems(got, KindNoWatch)) != 1 {
		t.Fatalf("uncovered goal: items = %+v, want no run-stopped item and the no-watch item", got)
	}
	live := noWatchOpts(deadRun([]string{"g1"}))
	live.RunPID, live.RunGoals = 42, func(string) bool { return true }
	if got := deadItems(f, live); len(kindItems(got, KindRunStopped)) != 0 {
		t.Fatalf("live run: items = %+v, want no run-stopped item", got)
	}
	if got := deadItems(f, noWatchOpts(nil)); len(kindItems(got, KindRunStopped)) != 0 {
		t.Fatalf("released lock: items = %+v, want no run-stopped item", got)
	}
}
