package reconcile_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// recorder is an Executor that records the actions it is given; Land records the task landed
// in the store, as the real executor does.
type recorder struct {
	t     *testing.T
	st    *store.Store
	calls []string
}

func (r *recorder) note(a reconcile.Action) error {
	r.calls = append(r.calls, string(a.Kind)+" "+a.TaskID)
	return nil
}

func (r *recorder) Land(_ context.Context, a reconcile.Action) error {
	storetest.SetStatus(r.t, r.st, a.TaskID, store.TaskLanded)
	return r.note(a)
}
func (r *recorder) Restack(_ context.Context, a reconcile.Action) error    { return r.note(a) }
func (r *recorder) Gate(_ context.Context, a reconcile.Action) error       { return r.note(a) }
func (r *recorder) Republish(_ context.Context, a reconcile.Action) error  { return r.note(a) }
func (r *recorder) Block(_ context.Context, a reconcile.Action) error      { return r.note(a) }
func (r *recorder) WaitParent(_ context.Context, a reconcile.Action) error { return r.note(a) }
func (r *recorder) Skip(_ context.Context, a reconcile.Action) error       { return r.note(a) }

// mergedParent publishes the stack and merges a's review into the remote main: a pass lands a
// and restacks b onto main.
func mergedParent(t *testing.T) (*stack, *recorder) {
	t.Helper()
	f := newStack(t)
	f.publishBoth(t)
	f.mergeReview(t, f.a.TaskID)
	git(t, f.root, "fetch", "-q", "origin")
	return f, &recorder{t: t, st: f.d.Store}
}

func TestPassExecutesActionsInOrder(t *testing.T) {
	f, r := mergedParent(t)
	var before []string
	f.d.BeforeAct = func(a reconcile.Action) { before = append(before, string(a.Kind)+" "+a.TaskID) }
	rep, err := reconcile.Run(context.Background(), f.d, r)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := []string{"land " + f.a.TaskID, "restack " + f.b.TaskID}
	if !reflect.DeepEqual(r.calls, want) || !reflect.DeepEqual(before, want) {
		t.Fatalf("executed %v, BeforeAct %v, want %v", r.calls, before, want)
	}
	if len(rep.Executed) != 2 || len(rep.Skipped) != 0 || rep.Executed[1].Onto != "main" || !rep.Executed[1].Landed {
		t.Fatalf("report = %+v", rep)
	}
}

func TestPassSkipsStaleActionWithItsDescendants(t *testing.T) {
	f, r := mergedParent(t)
	f.d.BeforeAct = func(a reconcile.Action) {
		if a.TaskID == f.a.TaskID {
			f.moveHead(t, f.a.TaskID, "a2.txt") // a changes between the decision and the land
		}
	}
	rep, err := reconcile.Run(context.Background(), f.d, r)
	if err != nil {
		t.Fatalf("Run: %v (a changed task is not an error)", err)
	}
	if len(r.calls) != 0 {
		t.Fatalf("executed %v, want nothing", r.calls)
	}
	if len(rep.Skipped) != 2 || rep.Skipped[0].TaskID != f.a.TaskID || !strings.Contains(rep.Skipped[0].Reason, "head moved") ||
		rep.Skipped[1].TaskID != f.b.TaskID || !strings.Contains(rep.Skipped[1].Reason, "dependency "+f.a.TaskID+" was skipped") {
		t.Fatalf("skipped = %+v", rep.Skipped)
	}
	if tk, _ := f.d.Store.GetTask(context.Background(), f.a.TaskID); tk.Status != store.TaskPublished {
		t.Errorf("a is %s, want it left published", tk.Status)
	}
}

func TestPassStopsOnRecheckError(t *testing.T) {
	f, r := mergedParent(t)
	f.d.MergeRecheckInterval = -1
	f.fetchErr = errors.New("remote unreachable")
	rep, err := reconcile.Run(context.Background(), f.d, r)
	if err == nil || !strings.Contains(err.Error(), "remote unreachable") {
		t.Fatalf("Run error = %v, want the fetch failure", err)
	}
	if len(r.calls) != 0 || len(rep.Executed) != 0 || len(rep.Skipped) != 0 {
		t.Fatalf("executed %v, report %+v; want the pass stopped before any action", r.calls, rep)
	}
}
