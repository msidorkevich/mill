package reconcile_test

import (
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/store"
)

func TestDecideLandsMergedFailedPendingAndIdleRunningTasksWithPublishedCommit(t *testing.T) {
	t.Parallel()
	s := snap(
		merged(published(task("f", store.TaskFailed, "main", "hf"), "review/f", "pf")),
		merged(published(task("p", store.TaskPending, "main", "hp"), "review/p", "pp")),
		merged(published(task("r", store.TaskRunning, "main", "hr"), "review/r", "pr")),
	)
	got := kinds(reconcile.Decide(s))
	want := [][2]string{{"f", "land"}, {"p", "land"}, {"r", "land"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("actions = %v, want %v", got, want)
	}
	if a := find(t, reconcile.Decide(s), "r"); a.Expect.Status != store.TaskRunning {
		t.Fatalf("land of r expects %s, want running", a.Expect.Status)
	}
}

func TestDecideDoesNotLandMergedRunningTaskWhileAnAttemptRuns(t *testing.T) {
	t.Parallel()
	r := merged(published(task("r", store.TaskRunning, "main", "hr"), "review/r", "pr"))
	r.AttemptRunning = true
	for _, a := range reconcile.Decide(snap(r)) {
		if a.Kind == reconcile.Land {
			t.Fatalf("actions = %v, want no land while its attempt runs", kinds(reconcile.Decide(snap(r))))
		}
	}
}

func TestDecideDoesNotLandMergedTaskWithoutPublishedCommit(t *testing.T) {
	t.Parallel()
	for _, st := range []string{store.TaskPending, store.TaskFailed, store.TaskRunning, store.TaskBlocked} {
		if got := reconcile.Decide(snap(merged(task("a", st, "main", "ha")))); len(got) != 0 {
			t.Errorf("%s task: actions = %v, want none", st, kinds(got))
		}
	}
	for _, st := range []string{store.TaskLanded, store.TaskDropped} {
		if got := reconcile.Decide(snap(merged(published(task("a", st, "main", "ha"), "review/a", "pa")))); len(got) != 0 {
			t.Errorf("%s task: actions = %v, want none", st, kinds(got))
		}
	}
}
