package store

import (
	"context"
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/taskspec"
)

func TestTaskSpecRoundTripsThroughCreateAndUpdate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)

	assertLists := func(t *testing.T, id string, want taskspec.Spec) {
		t.Helper()
		got, err := s.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Owns, want.Owns) {
			t.Errorf("%s owns = %q; want %q", id, got.Owns, want.Owns)
		}
		if !reflect.DeepEqual(got.Checks, want.Checks) {
			t.Errorf("%s checks = %q; want %q", id, got.Checks, want.Checks)
		}
		if !reflect.DeepEqual(got.Acceptance, want.Acceptance) {
			t.Errorf("%s acceptance = %q; want %q", id, got.Acceptance, want.Acceptance)
		}
		if got.Title != want.Title || got.Spec.Spec != want.Spec || got.Size != want.Size {
			t.Errorf("%s = %+v; want %+v", id, got.Spec, want)
		}
	}

	// A standalone task: CreateTask, then UpdateTaskSpec.
	solo := addTaskSpec("solo")
	solo.Owns = []string{"internal/solo/**", "docs/solo.md"}
	solo.Checks = []string{"go test ./internal/solo/", `go vet "./..."`}
	solo.Acceptance = []string{"first", "second"}
	if err := s.CreateTask(ctx, solo); err != nil {
		t.Fatal(err)
	}
	assertLists(t, "solo", solo)
	solo.Title = "Edited solo"
	solo.Spec = "edited body"
	solo.Owns = []string{"internal/other/[ab].go"}
	solo.Checks = []string{"make check"}
	solo.Acceptance = []string{"third"}
	if err := s.UpdateTaskSpec(ctx, solo); err != nil {
		t.Fatal(err)
	}
	assertLists(t, "solo", solo)

	// A goal task: insertGoalTaskTx (through ApproveGoal), then UpdateGoalTaskSpec.
	goalID := addTaskGoal(t, s, GoalApproved)
	id := TaskID(goalID, "a")
	created := addTaskSpec("a")
	created.Owns = []string{"a.go"}
	assertLists(t, id, created)
	upd := addTaskSpec("a")
	upd.Title = "Edited a"
	upd.Spec = "new body"
	upd.Owns = []string{"x/**", "y.go"}
	upd.Checks = []string{"go test -run Y ./y/", "go test ./x/..."}
	upd.Acceptance = []string{"one", "two", "three"}
	if err := s.UpdateGoalTaskSpec(ctx, id, upd); err != nil {
		t.Fatal(err)
	}
	assertLists(t, id, upd)
}
