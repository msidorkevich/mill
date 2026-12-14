package keeper

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// fanInSkipReason returns the reason the result lists id as skipped with, or "".
func fanInSkipReason(res Result, id string) string {
	for _, sk := range res.Skipped {
		if sk.TaskID == id {
			return sk.Reason
		}
	}
	return ""
}

func TestKeepPassListsUnmovedFanInTaskAsSkipped(t *testing.T) {
	t.Parallel()
	f := setupFanIn(t, "true", runner.Script{})
	res := f.pass(t)
	const want = "fan-in task: its dependencies have not moved since its last restack"
	if got := fanInSkipReason(res, fanInID); got != want {
		t.Fatalf("skip reason = %q, want %q\nresult = %+v\n%s", got, want, res, f.out)
	}
	if !strings.Contains(f.out.String(), fanInID+": skipped: "+want) {
		t.Errorf("pass output lacks the skip:\n%s", f.out)
	}
	f.assertFanInUnchanged(t)
}

func TestKeepPassListsCleanlyMergingFanInTaskAsSkipped(t *testing.T) {
	t.Parallel()
	f := setupFanIn(t, "true", runner.Script{})
	f.moveParent(t, "g2/b", f.bWT, "b2.txt", "b2\n")
	res := f.pass(t)
	const want = "fan-in task: merges cleanly with every dependency"
	if got := fanInSkipReason(res, fanInID); got != want {
		t.Fatalf("skip reason = %q, want %q\nresult = %+v\n%s", got, want, res, f.out)
	}
	if !strings.Contains(f.out.String(), fanInID+": skipped: "+want) {
		t.Errorf("pass output lacks the skip:\n%s", f.out)
	}
	f.assertFanInUnchanged(t)
}

// fanInSkipStep runs the executor's step for id with a pass keeper over e's store and returns
// the pass's result; the step's action fails the test if it runs.
func fanInSkipStep(t *testing.T, e *env, id string) Result {
	t.Helper()
	var res Result
	k := &keeper{Options: e.o, upstream: e.o.Cfg.Remote + "/" + e.o.Cfg.BaseBranch, res: &res, fanInBad: map[string]bool{}}
	x := newExecutor(k, nil, reconcile.Deps{})
	defer x.close()
	err := x.step(context.Background(), id, func(*keeper, store.Task, store.Branch) error {
		t.Errorf("step acted on %s", id)
		return nil
	})
	if err != nil {
		t.Fatalf("step: %v\n%s", err, e.out)
	}
	return res
}

func TestKeepStepListsTaskWithoutBranchAsSkipped(t *testing.T) {
	t.Parallel()
	e := setupWith(t, "true", runner.Script{}, taskspec.Spec{ID: "b", Title: "Task b", Kind: "implement",
		Spec: "write b", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"})
	res := fanInSkipStep(t, e, "g1/b")
	const want = "no branch recorded for the task"
	if got := fanInSkipReason(res, "g1/b"); got != want {
		t.Fatalf("skip reason = %q, want %q\nresult = %+v\n%s", got, want, res, e.out)
	}
	if !strings.Contains(e.out.String(), "g1/b: skipped: "+want) {
		t.Errorf("output lacks the skip:\n%s", e.out)
	}
}

func TestKeepStepListsTaskWithUnnamedBranchAsSkipped(t *testing.T) {
	t.Parallel()
	e := setupWith(t, "true", runner.Script{}, taskspec.Spec{ID: "b", Title: "Task b", Kind: "implement",
		Spec: "write b", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"})
	if err := e.o.Store.SaveBranch(context.Background(), store.Branch{TaskID: "g1/b", Base: "main"}); err != nil {
		t.Fatal(err)
	}
	res := fanInSkipStep(t, e, "g1/b")
	const want = "the task's recorded branch has no name"
	if got := fanInSkipReason(res, "g1/b"); got != want {
		t.Fatalf("skip reason = %q, want %q\nresult = %+v\n%s", got, want, res, e.out)
	}
	if !strings.Contains(e.out.String(), "g1/b: skipped: "+want) {
		t.Errorf("output lacks the skip:\n%s", e.out)
	}
}
