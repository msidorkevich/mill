package scheduler

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
)

func TestLandedFixStartsTheTaskAgainOnceItIsMoved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, o := range map[string]struct{ reason, want string }{
		"moved":    {"", store.TaskVerified},
		"conflict": {"it conflicts", store.TaskBlocked},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, g := newGoal(t, task{id: "a"})
			a := store.TaskID(g, "a")
			f := newFake(s)
			up := &baseCheckRecorder{reason: o.reason}
			runs := 0
			runTask := func(ctx context.Context, id string) (pipeline.Outcome, error) {
				if runs++; runs > 1 {
					return f.run(ctx, id)
				}
				if err := s.SetTaskStatus(ctx, id, store.TaskRunning, store.PhaseGate, ""); err != nil {
					return pipeline.Outcome{}, err
				}
				if _, err := s.AppendEvent(ctx, "gate-flaky-blocked", "", id, store.GateFlakyBlockedData{Attempt: 1, Landed: []string{"g9"}}); err != nil {
					return pipeline.Outcome{}, err
				}
				const reason = "flaky test TestX is fixed on main (g9); moving onto it"
				err := s.SetTaskStatus(ctx, id, store.TaskPending, "", reason)
				return pipeline.Outcome{Status: store.TaskPending, Reason: reason, FixLanded: []string{"g9"}}, err
			}
			out := &syncBuf{}
			sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: runTask, Sleep: pollSleep, Out: out}
			waitAll(t, runAll(ctx, sch, RunOptions{Options: Options{BringUpToDate: up.check}}))
			if got := up.called(); len(got) != 1 || got[0] != a {
				t.Errorf("BringUpToDate calls = %v, want [%s]", got, a)
			}
			if tk := status(t, s, a); tk.Status != o.want || tk.Reason != o.reason {
				t.Errorf("task = %s (%s), want %s (%s)\n%s", tk.Status, tk.Reason, o.want, o.reason, out)
			}
		})
	}
}
