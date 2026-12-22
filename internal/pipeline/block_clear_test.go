package pipeline

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

func blockedClear(t *testing.T, e *env, id string) *store.BlockClear {
	t.Helper()
	tk, err := e.p.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked {
		t.Fatalf("task %s is %s, want blocked\n%s", id, tk.Status, e.out)
	}
	if tk.BlockClear == nil {
		t.Fatalf("task %s has no recorded clear condition\n%s", id, e.out)
	}
	return tk.BlockClear
}

func TestBlockRecordsClearReachableAfterUnreachableImplementer(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q hello hello.txt", runner.Script{
		runner.RoleImplementer: {unreachable()},
	}, nil)
	e.task(t, "t1")
	e.run(t, "t1")
	if c := blockedClear(t, e, "t1"); c.Kind != store.ClearReachable || !c.Free {
		t.Fatalf("clear = %+v, want reachable and free", c)
	}
}

func TestBlockRecordsClearGoalLandsForFlakyGateOnFirstAttempt(t *testing.T) {
	t.Parallel()
	cmd, _ := flakyBlockCmd(t, "TestX/sub")
	e := setup(t, cmd, flakyBlockScript(2), nil)
	e.p.Cfg.AutoApproveFlakyFix = false
	flakyBlockBase(t, e, "TestX")
	e.task(t, "one")
	e.run(t, "one")
	goals := flakyBlockGoals(t, e)
	if len(goals) != 1 {
		t.Fatalf("goals = %+v, want one fix goal\n%s", goals, e.out)
	}
	want := store.BlockClear{Kind: store.ClearGoalLands, Ref: goals[0].ID}
	if c := blockedClear(t, e, "one"); !reflect.DeepEqual(*c, want) {
		t.Fatalf("clear = %+v, want %+v", *c, want)
	}
}

func TestBlockRecordsClearOperatorAtMaxAttempts(t *testing.T) {
	t.Parallel()
	e := setup(t, loopVaryingGate, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a": "1"}), impl(map[string]string{"a": "2"})},
	}, func(c *config.Config) { c.MaxAttempts = 2 })
	e.task(t, "stuck")
	out := e.run(t, "stuck")
	if !strings.Contains(out.Reason, "not verified after 2 attempt(s)") {
		t.Fatalf("outcome = %+v", out)
	}
	if c := blockedClear(t, e, "stuck"); c.Kind != store.ClearOperator || c.Ref != "" || c.Free {
		t.Fatalf("clear = %+v, want operator", c)
	}
}

func TestBlockRecordsClearErrorFailsTheBlockStep(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{}, nil)
	e.task(t, "t1") // pending: the store refuses a clear condition for it
	err := e.p.recordBlockClear(context.Background(), "t1", Outcome{})
	if err == nil || !strings.Contains(err.Error(), "what clears the block") || !strings.Contains(err.Error(), "not blocked") {
		t.Fatalf("err = %v, want it to say what failed", err)
	}
}
