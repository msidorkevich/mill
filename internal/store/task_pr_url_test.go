package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// tpuCheck fails unless both GetTask and GoalTasks give each task of goal the PR URL in want.
func tpuCheck(t *testing.T, s *Store, goal string, want map[string]string) {
	t.Helper()
	ctx := context.Background()
	tasks, err := s.GoalTasks(ctx, goal)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != len(want) {
		t.Fatalf("GoalTasks returned %d tasks, want %d", len(tasks), len(want))
	}
	for _, listed := range tasks {
		got, err := s.GetTask(ctx, listed.ID)
		if err != nil {
			t.Fatal(err)
		}
		if listed.PRURL != want[listed.ID] || got.PRURL != want[listed.ID] {
			t.Errorf("%s: PRURL from GoalTasks %q, from GetTask %q; want %q", listed.ID, listed.PRURL, got.PRURL, want[listed.ID])
		}
	}
}

func TestTaskPRURLIsTheBranchPRURL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "mill.db"))
	g, err := s.CreateGoal(ctx, "t", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, goalPlan()); err != nil {
		t.Fatal(err)
	}
	goal := g.ID
	withURL, noURL, noBranch := goal+"/a", goal+"/b", goal+"/c"
	for _, id := range []string{withURL, noURL} {
		if err := s.SaveBranch(ctx, Branch{TaskID: id, Name: "mill/" + id, Base: "main", BaseSHA: "abc"}); err != nil {
			t.Fatal(err)
		}
	}
	const url = "https://github.com/o/r/pull/1650"
	if err := s.RecordHookRun(ctx, goal, withURL, HookRunData{Event: "publish", OutputTail: "opened " + url}); err != nil {
		t.Fatal(err)
	}

	tpuCheck(t, s, goal, map[string]string{withURL: url, noURL: "", noBranch: ""})

	task, err := s.GetTask(ctx, withURL)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), url) {
		t.Errorf("task JSON contains the PR URL: %s", data)
	}
}
