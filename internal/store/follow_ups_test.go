package store

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fupFinding is a verifier finding as RecordFollowUps receives it.
type fupFinding struct {
	File  string `json:"file"`
	Line  int    `json:"line,omitempty"`
	Issue string `json:"issue"`
}

// fupGoal approves a goal with the plan's three tasks and returns its id and task ids in plan
// order.
func fupGoal(t *testing.T, s *Store) (string, []string) {
	t.Helper()
	ctx := context.Background()
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, goalPlan()); err != nil {
		t.Fatal(err)
	}
	tasks, err := s.GoalTasks(ctx, g.ID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, task := range tasks {
		ids = append(ids, task.ID)
	}
	return g.ID, ids
}

func fupRecord(t *testing.T, s *Store, taskID string, attempt int, findings ...fupFinding) {
	t.Helper()
	if err := s.RecordFollowUps(context.Background(), taskID, attempt, findings); err != nil {
		t.Fatalf("RecordFollowUps(%s, %d): %v", taskID, attempt, err)
	}
}

// fupKeys clears the times of follow-ups, which the tests do not compare.
func fupKeys(ups []FollowUp) []FollowUp {
	out := make([]FollowUp, 0, len(ups))
	for _, u := range ups {
		u.At = time.Time{}
		out = append(out, u)
	}
	return out
}

func TestFollowUpsReturnedOnlyForTheGoalsTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	goal, tasks := fupGoal(t, s)
	other, otherTasks := fupGoal(t, s)
	if goal == other {
		t.Fatalf("goals share id %s", goal)
	}
	fupRecord(t, s, tasks[0], 1, fupFinding{File: "a.go", Line: 3, Issue: "unused helper"})
	fupRecord(t, s, tasks[1], 2, fupFinding{File: "b.go", Issue: "missing doc"})
	fupRecord(t, s, otherTasks[0], 1, fupFinding{File: "c.go", Line: 9, Issue: "other goal finding"})

	got, err := s.GoalFollowUps(ctx, goal)
	if err != nil {
		t.Fatal(err)
	}
	want := []FollowUp{
		{TaskID: tasks[0], Attempt: 1, File: "a.go", Line: 3, Issue: "unused helper"},
		{TaskID: tasks[1], Attempt: 2, File: "b.go", Issue: "missing doc"},
	}
	if !reflect.DeepEqual(fupKeys(got), want) {
		t.Errorf("GoalFollowUps(%s) = %+v, want %+v", goal, fupKeys(got), want)
	}
	for _, u := range got {
		if u.At.IsZero() {
			t.Errorf("follow-up %+v has no time", u)
		}
	}
}

func TestFollowUpsListedInTaskOrderThenOldestFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	goal, tasks := fupGoal(t, s)
	// The later task is recorded first: the order must still follow the plan.
	fupRecord(t, s, tasks[1], 1, fupFinding{File: "b.go", Issue: "second task"})
	fupRecord(t, s, tasks[0], 1, fupFinding{File: "a.go", Issue: "first task, first"})
	fupRecord(t, s, tasks[0], 2, fupFinding{File: "a.go", Issue: "first task, later"})

	got, err := s.GoalFollowUps(ctx, goal)
	if err != nil {
		t.Fatal(err)
	}
	var issues []string
	for _, u := range got {
		issues = append(issues, u.Issue)
	}
	want := []string{"first task, first", "first task, later", "second task"}
	if !reflect.DeepEqual(issues, want) {
		t.Errorf("issues = %v, want %v", issues, want)
	}
}

func TestFollowUpsRepeatedFindingListedOnceWithLatestAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	goal, tasks := fupGoal(t, s)
	fupRecord(t, s, tasks[0], 1, fupFinding{File: "a.go", Line: 4, Issue: "long function"})
	fupRecord(t, s, tasks[0], 2, fupFinding{File: "a.go", Line: 12, Issue: "long function"})
	fupRecord(t, s, tasks[0], 3, fupFinding{File: "a.go", Issue: "long function"}, fupFinding{File: "a.go", Issue: "other issue"})
	// The same issue in another file is another finding.
	fupRecord(t, s, tasks[0], 3, fupFinding{File: "b.go", Line: 1, Issue: "long function"})

	got, err := s.GoalFollowUps(ctx, goal)
	if err != nil {
		t.Fatal(err)
	}
	want := []FollowUp{
		{TaskID: tasks[0], Attempt: 3, File: "a.go", Issue: "long function"},
		{TaskID: tasks[0], Attempt: 3, File: "a.go", Issue: "other issue"},
		{TaskID: tasks[0], Attempt: 3, File: "b.go", Line: 1, Issue: "long function"},
	}
	if !reflect.DeepEqual(fupKeys(got), want) {
		t.Errorf("GoalFollowUps = %+v, want %+v", fupKeys(got), want)
	}
}

func TestFollowUpsCorruptEventFailsNamingTheEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	goal, tasks := fupGoal(t, s)
	fupRecord(t, s, tasks[0], 1, fupFinding{File: "a.go", Issue: "fine"})
	// A verifier-follow-up whose data is not an object cannot be decoded.
	seq, err := s.AppendEvent(ctx, "verifier-follow-up", "", tasks[0], "not an object")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.GoalFollowUps(ctx, goal)
	if err == nil {
		t.Fatal("GoalFollowUps succeeded on a corrupt follow-up event")
	}
	for _, want := range []string{"follow-up event", strconv.FormatInt(seq, 10), tasks[0]} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

func TestFollowUpsGoalWithoutFollowUpsIsEmptyNonNil(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	goal, tasks := fupGoal(t, s)
	fupRecord(t, s, tasks[0], 1) // no findings: nothing to list

	got, err := s.GoalFollowUps(ctx, goal)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || len(got) != 0 {
		t.Errorf("GoalFollowUps = %#v, want an empty non-nil slice", got)
	}
}

func TestFollowUpsRecordedOnlyForExistingTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	if err := s.RecordFollowUps(ctx, "no-such-goal/a", 1, []fupFinding{{File: "a.go", Issue: "x"}}); err == nil {
		t.Fatal("RecordFollowUps succeeded for a task that does not exist")
	}
}
