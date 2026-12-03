package store

import (
	"context"
	"testing"
)

// storeSeedStatus puts task id in status by walking the shortest chain of allowed transitions
// from the status it has now, as storetest.SetStatus does; it exists because tests in package
// store cannot import storetest. A dropped target walks to pending or blocked, whichever is
// nearer, and then drops the task through DropTask. It fails the test when no chain reaches
// status or a step is refused.
func storeSeedStatus(t testing.TB, s *Store, id, status string) {
	t.Helper()
	ctx := context.Background()
	task, err := s.GetTask(ctx, id)
	if err != nil {
		t.Fatalf("storeSeedStatus: task %s to %s: read its current status: %v", id, status, err)
		return
	}
	from := task.Status

	walk := func(path []string) bool {
		prev := from
		for _, next := range path {
			if err := s.SetTaskStatus(ctx, id, next, "", ""); err != nil {
				t.Fatalf("storeSeedStatus: task %s from %s to %s: step %s -> %s: %v", id, from, status, prev, next, err)
				return false
			}
			prev = next
		}
		return true
	}

	if status == TaskDropped {
		if from == TaskDropped {
			return
		}
		var best []string
		found := false
		for _, cand := range []string{TaskPending, TaskBlocked} {
			p, err := TaskStatusPath(from, cand)
			if err != nil {
				continue
			}
			if !found || len(p) < len(best) {
				best, found = p, true
			}
		}
		if !found {
			t.Fatalf("storeSeedStatus: task %s from %s to %s: no path to pending or blocked to drop it", id, from, status)
			return
		}
		if !walk(best) {
			return
		}
		if err := s.DropTask(ctx, id, ""); err != nil {
			t.Fatalf("storeSeedStatus: task %s from %s to %s: drop: %v", id, from, status, err)
		}
		return
	}

	path, err := TaskStatusPath(from, status)
	if err != nil {
		t.Fatalf("storeSeedStatus: task %s from %s to %s: %v", id, from, status, err)
		return
	}
	walk(path)
}
