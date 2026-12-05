package store

import (
	"context"
	"reflect"
	"testing"
)

func TestGoalReviewHeadsListsPublishedAndEventSHAs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := addTaskGoal(t, s, GoalApproved)
	a, b := g+"/a", g+"/b"
	if err := s.SaveBranch(ctx, Branch{TaskID: a, Name: "mill/" + a, Base: "main", PublishedRef: "review/" + a, PublishedSHA: "s2"}); err != nil {
		t.Fatal(err)
	}
	for _, sha := range []string{"s1", "s2"} {
		if _, err := s.AppendEvent(ctx, "task-published", g, a, map[string]string{"sha": sha}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AppendEvent(ctx, "task-gate", g, b, map[string]string{"sha": "nope"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GoalReviewHeads(ctx, g)
	if err != nil {
		t.Fatal(err)
	}
	want := []ReviewHeads{{TaskID: a, Status: TaskPending, PublishedSHA: "s2", SHAs: []string{"s2", "s1"}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("GoalReviewHeads = %+v, want %+v", got, want)
	}
}
