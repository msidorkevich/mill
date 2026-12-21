package scheduler

import (
	"context"
	"slices"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// critPathStarts runs a goal of the given tasks with one agent slot and returns the local ids
// in the order the fake runner started them.
func critPathStarts(t *testing.T, tasks ...task) []string {
	t.Helper()
	s, g := newGoal(t, tasks...)
	f := newFake(s)
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Sleep: pollSleep}
	res, err := sch.RunGoal(context.Background(), g, Options{})
	if err != nil || res.Status != store.GoalDone {
		t.Fatalf("run = %+v, %v", res, err)
	}
	local := map[string]string{}
	for _, x := range tasks {
		local[store.TaskID(g, x.id)] = x.id
	}
	var order []string
	for range tasks {
		order = append(order, local[f.waitStart(t)])
	}
	return order
}

func TestCriticalPathStartsLongestChainFirst(t *testing.T) {
	t.Parallel()
	got := critPathStarts(t, task{id: "x"}, task{id: "a"}, task{id: "b", deps: []string{"a"}}, task{id: "c", deps: []string{"b"}})
	// a heads three unfinished tasks; once it is done, b (two) is ahead of x (one).
	if want := []string{"a", "b", "x", "c"}; !slices.Equal(got, want) {
		t.Errorf("start order = %v, want %v", got, want)
	}
}

func TestCriticalPathEqualChainsStartInPlanOrder(t *testing.T) {
	t.Parallel()
	got := critPathStarts(t, task{id: "z"}, task{id: "m"}, task{id: "a"},
		task{id: "z2", deps: []string{"z"}}, task{id: "m2", deps: []string{"m"}}, task{id: "a2", deps: []string{"a"}})
	if want := []string{"z", "m", "a", "z2", "m2", "a2"}; !slices.Equal(got, want) {
		t.Errorf("start order = %v, want %v", got, want)
	}
}
