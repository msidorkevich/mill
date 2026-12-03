// Package storetest holds helpers for tests that need tasks in the store in a given state.
package storetest

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// SetStatus puts task id in status by walking the shortest chain of allowed transitions from
// the status it has now, so every step records its events and side effects as the harness
// would. A dropped target walks to pending or blocked, whichever is nearer, and then drops the
// task through DropTask. When no chain reaches status, or a step fails, it fails the test.
func SetStatus(t testing.TB, s *store.Store, id, status string) {
	t.Helper()
	ctx := context.Background()
	task, err := s.GetTask(ctx, id)
	if err != nil {
		t.Fatalf("storetest.SetStatus: task %s to %s: read its current status: %v", id, status, err)
		return
	}
	from := task.Status

	target := status
	if status == store.TaskDropped {
		if from == store.TaskDropped {
			return
		}
		target = ""
		var path []string
		var errs []error
		for _, cand := range []string{store.TaskPending, store.TaskBlocked} {
			p, err := store.TaskStatusPath(from, cand)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if target == "" || len(p) < len(path) {
				target, path = cand, p
			}
		}
		if target == "" {
			t.Fatalf("storetest.SetStatus: task %s from %s to %s: walk to pending or blocked to drop it: %v", id, from, status, errs)
			return
		}
		if !walk(t, s, id, from, status, path) {
			return
		}
		if err := s.DropTask(ctx, id, ""); err != nil {
			t.Fatalf("storetest.SetStatus: task %s from %s to %s: step %s -> %s: %v", id, from, status, target, store.TaskDropped, err)
		}
		return
	}

	path, err := store.TaskStatusPath(from, target)
	if err != nil {
		t.Fatalf("storetest.SetStatus: task %s from %s to %s: %v", id, from, status, err)
		return
	}
	walk(t, s, id, from, status, path)
}

// walk sets task id to each status of path in turn, failing the test on the first refused
// step. from and want are the original and the wanted status, for the failure message. It
// reports whether every step succeeded.
func walk(t testing.TB, s *store.Store, id, from, want string, path []string) bool {
	t.Helper()
	prev := from
	for _, next := range path {
		if err := s.SetTaskStatus(context.Background(), id, next, "", ""); err != nil {
			t.Fatalf("storetest.SetStatus: task %s from %s to %s: step %s -> %s: %v", id, from, want, prev, next, err)
			return false
		}
		prev = next
	}
	return true
}
