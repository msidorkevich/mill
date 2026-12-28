package needs

import (
	"reflect"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

var deadStop = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

func deadRun(goals []string) *DeadRun {
	return &DeadRun{PID: 77, RunID: "r1", Goals: goals, StoppedAt: deadStop,
		Log: "/tmp/run.log", LogTail: []string{"line one", "line two"}}
}

func deadItems(f *fixture, opts Options) []Item {
	f.t.Helper()
	opts.Base, opts.Root = "main", f.t.TempDir()
	got, err := Compute(f.ctx, f.s, opts)
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}

func TestRunStoppedItemReplacesPendingItem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"})
	got := deadItems(f, Options{DeadRun: deadRun(nil)})
	want := []Item{{Kind: KindRunStopped, GoalID: "g1", Title: "goal",
		What:    "run of g1 was interrupted at 2026-03-04 05:06 UTC (pid 77); 2 tasks wait for a run",
		Reason:  "line one\nline two",
		Command: "mill run g1", Key: "R"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Compute = %+v, want %+v", got, want)
	}
}

func TestRunStoppedItemReplacesUncoveredItem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.status("g1/a", store.TaskRunning)
	f.status("g1/a", store.TaskVerified)
	f.publish("g1/a", "main", "")
	got := deadItems(f, Options{DeadRun: deadRun([]string{"g1"})})
	for _, it := range got {
		if it.Kind == KindUncovered {
			t.Fatalf("items = %+v, want no uncovered item", got)
		}
	}
	var stopped []Item
	for _, it := range got {
		if it.Kind == KindRunStopped {
			stopped = append(stopped, it)
		}
	}
	if len(stopped) != 1 || stopped[0].Command != "mill run g1" || stopped[0].Key != "R" || stopped[0].Info {
		t.Fatalf("run-stopped items = %+v, want one with command mill run g1 and key R", stopped)
	}
}

func TestRunStoppedWithoutLogSaysSo(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	d := deadRun(nil)
	d.Log, d.LogTail = "", nil
	got := deadItems(f, Options{DeadRun: d})
	if len(got) != 1 || got[0].Reason != "no run log recorded" {
		t.Fatalf("Compute = %+v, want one item with reason %q", got, "no run log recorded")
	}
}

func TestRunStoppedCoversOnlyListedGoals(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.goal([]string{"b"})
	got := deadItems(f, Options{DeadRun: deadRun([]string{"g1"})})
	kinds := map[string]string{}
	for _, it := range got {
		kinds[it.GoalID] = it.Kind
	}
	if len(got) != 2 || kinds["g1"] != KindRunStopped || kinds["g2"] != KindRunGoal {
		t.Fatalf("Compute = %+v, want run-stopped for g1 and run-goal for g2", got)
	}
}

func TestLiveRunBeatsDeadRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	got := deadItems(f, Options{DeadRun: deadRun(nil), RunPID: 42, RunGoals: func(string) bool { return true }})
	if len(got) != 1 || got[0].Kind != KindRunCovers {
		t.Fatalf("Compute = %+v, want only the run-covers item", got)
	}
}
