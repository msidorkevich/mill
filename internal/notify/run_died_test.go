package notify

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

func TestDeliverRunDiedRunsHookOncePerDeadRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "a")
	cfg := f.config(f.hookScript(""))
	f.deliver(f.s, cfg, Options{})

	_, err := f.s.RecordRunDied(f.ctx, f.goalID, store.RunDiedData{RunID: "r-1", PID: 4242, Goals: []string{f.goalID},
		StoppedAt: "2026-12-09T11:30:00Z", Log: "run.log", LogTail: []string{"boom", "bang"}})
	if err != nil {
		t.Fatal(err)
	}
	f.deliver(f.s, cfg, Options{})
	f.deliver(f.s, cfg, Options{})

	var got []delivery
	for _, d := range f.deliveries() {
		if d.event == hook.EventRunDied {
			got = append(got, d)
		}
	}
	if len(got) != 1 {
		t.Fatalf("run_died hook ran %d times, want 1; deliveries %+v", len(got), f.deliveries())
	}
	d := got[0].doc
	if d.Event != hook.EventRunDied || d.GoalID != f.goalID {
		t.Errorf("document event %q goal %q, want run_died of %s", d.Event, d.GoalID, f.goalID)
	}
	if !strings.Contains(d.Reason, "the run (pid 4242) stopped at 2026-12-09 11:30 UTC") || !strings.Contains(d.Reason, "boom\nbang") {
		t.Errorf("reason = %q, want the pid, the stop time and the log tail", d.Reason)
	}
}
