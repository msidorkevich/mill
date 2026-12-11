package syncer

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/store"
)

func TestSyncFlakyGoalKeepsTheRestackedTaskVerifiedAndApproved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := stackedGoal(t, false)
	out := &bytes.Buffer{}
	o.Out = out
	o.Cfg.GateRerun = true
	o.Cfg.Rerun = &config.RerunRule{Cmd: "true {tests} {args}"} // the re-run passes
	o.Cfg.CheckCmd = `printf -- '{"Action":"fail","Package":"example.com/a","Test":"TestA","Elapsed":0}\n' > "$MILL_TEST_REPORT_DIR/go.json"; exit 1`
	if err := o.Store.ApproveTask(ctx, "g1/b", 1); err != nil {
		t.Fatal(err)
	}
	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Restacked) != 1 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v, want g1/b restacked", res)
	}
	if tk, err := o.Store.GetTask(ctx, "g1/b"); err != nil || tk.Status != store.TaskVerified || !tk.Approved || tk.ApprovedAttempt != 1 {
		t.Errorf("g1/b = %+v, %v; want it verified and approved", tk, err)
	}
	goals, err := o.Store.ListGoals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(goals) != 2 || goals[1].Status != store.GoalDraft || goals[1].Title != "Fix the flaky test TestA" {
		t.Fatalf("goals = %+v, want g1 and a draft to fix TestA", goals)
	}
	if !strings.Contains(out.String(), "created goal g2 (draft): Fix the flaky test TestA") {
		t.Errorf("output does not name the new goal:\n%s", out)
	}
}
