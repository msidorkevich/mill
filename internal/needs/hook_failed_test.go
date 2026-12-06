package needs

import (
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// hookRun records a publish or update hook run of id.
func (f *fixture) hookRun(id, event string, exit int, timedOut bool, tail string) {
	f.t.Helper()
	g, _ := store.SplitTaskID(id)
	if _, err := f.s.AppendEvent(f.ctx, "hook-run", g, id, map[string]any{"event": event, "exit_code": exit, "timed_out": timedOut, "output_tail": tail}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) compute() []Item {
	f.t.Helper()
	got, err := Compute(f.ctx, f.s, Options{Base: "main", AutoPublish: true})
	if err != nil {
		f.t.Fatalf("Compute: %v", err)
	}
	return got
}

func TestPRNotOpenedForFailedPublishHook(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "")
	f.hookRun("g1/a", "publish", 1, false, "pushing\nerror: gh auth required\n")
	got := f.compute()
	if len(got) != 1 {
		t.Fatalf("Compute = %+v, want one item", got)
	}
	it := got[0]
	if it.Kind != KindHookFailed || it.What != "PR not opened: exit 1: error: gh auth required" ||
		it.Command != "mill hook run g1/a" || it.Key != HookRunKey || it.TaskID != "g1/a" {
		t.Errorf("item = %+v, want a hook-failed item \"PR not opened: exit 1: error: gh auth required\" with mill hook run g1/a", it)
	}
	var st string
	tasks, err := f.s.GoalTasks(f.ctx, "g1")
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range tasks {
		st = tk.Status
	}
	if st != store.TaskPublished {
		t.Errorf("task status = %s, want it to stay published", st)
	}
}

func TestPRNotOpenedReportsTimedOutHook(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "")
	f.hookRun("g1/a", "publish", -1, true, "waiting for gh")
	got := f.compute()
	if len(got) != 1 || got[0].Kind != KindHookFailed || got[0].What != "PR not opened: timed out" {
		t.Fatalf("Compute = %+v, want one item \"PR not opened: timed out\"", got)
	}
}

func TestHookFailedGoesBackToMergeAfterSuccessfulRerun(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "")
	f.hookRun("g1/a", "publish", 1, false, "boom")
	if got := f.compute(); len(got) != 1 || got[0].Kind != KindHookFailed {
		t.Fatalf("Compute = %+v, want one hook-failed item", got)
	}
	f.hookRun("g1/a", "publish", 0, false, "opened https://github.com/o/r/pull/77\n")
	got := f.compute()
	if len(got) != 1 || got[0].Kind != KindMerge || got[0].What != "review and merge PR #77 first" ||
		got[0].Key != "m" || got[0].PRURL != "https://github.com/o/r/pull/77" {
		t.Fatalf("Compute = %+v, want one merge item \"review and merge PR #77 first\"", got)
	}
}
