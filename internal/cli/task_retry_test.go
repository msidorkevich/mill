package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// taskRetryBlocked makes reopenRepo with g1/b and g1/c blocked.
func taskRetryBlocked(t *testing.T) string {
	t.Helper()
	root := reopenRepo(t)
	setStatus(t, root, "g1/b", store.TaskBlocked)
	setStatus(t, root, "g1/c", store.TaskBlocked)
	return root
}

func TestTaskRetryResetsOnlyThatTask(t *testing.T) {
	t.Parallel()
	root := taskRetryBlocked(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	r := run(t, root, nil, "task", "retry", "g1/c")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Retrying g1/c: back to pending and ready; start (or join with) `mill run g1`.") {
		t.Fatalf("task retry: %+v", r)
	}
	if c, _ := s.GetTask(ctx, "g1/c"); c.Status != store.TaskPending {
		t.Errorf("g1/c = %+v, want pending", c)
	}
	if b, _ := s.GetTask(ctx, "g1/b"); b.Status != store.TaskBlocked {
		t.Errorf("g1/b = %+v, want it left blocked", b)
	}
	if a, _ := s.GetTask(ctx, "g1/a"); a.Status != store.TaskVerified {
		t.Errorf("g1/a = %+v, want it left verified", a)
	}
}

func TestTaskRetryRefusesRejectedTask(t *testing.T) {
	t.Parallel()
	root := reopenRejected(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	r := run(t, root, nil, "task", "retry", "g1/a")
	if r.code != ExitError || !strings.Contains(r.stderr, "mill review reopen g1/a") {
		t.Errorf("task retry of a rejected task: %+v", r)
	}
	r = run(t, root, nil, "task", "retry", "g1/b")
	if r.code != ExitError || !strings.Contains(r.stderr, "g1/a was rejected") || !strings.Contains(r.stderr, "mill review reopen g1/a") {
		t.Errorf("task retry of a held task: %+v", r)
	}
	for _, id := range []string{"g1/a", "g1/b"} {
		if tk, _ := s.GetTask(ctx, id); tk.Status != store.TaskBlocked || tk.HeldBy != "g1/a" {
			t.Errorf("refused retry changed %s: %+v", id, tk)
		}
	}
}

func TestTaskRetryRefusesTaskNotBlockedOrFailed(t *testing.T) {
	t.Parallel()
	root := reopenRepo(t)
	r := run(t, root, nil, "task", "retry", "g1/c")
	if r.code != ExitError || !strings.Contains(r.stderr, "g1/c is verified") {
		t.Errorf("task retry of a verified task: %+v", r)
	}
}

func TestTaskRetryClearsBlockedGoal(t *testing.T) {
	t.Parallel()
	root := reopenRepo(t)
	setStatus(t, root, "g1/c", store.TaskBlocked)
	ctx := context.Background()
	s := openTestStore(t, root)
	reason := "task g1/c is blocked: its gate failed twice"
	if err := s.SetGoalStatus(ctx, "g1", store.GoalBlocked, reason); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "goal", "show", "g1"); !strings.Contains(r.stdout, "blocked") || !strings.Contains(r.stdout, reason) {
		t.Fatalf("goal show before the retry: %+v, want it blocked with its reason", r)
	}
	if r := run(t, root, nil, "task", "retry", "g1/c"); r.code != ExitOK {
		t.Fatalf("task retry: %+v", r)
	}
	r := run(t, root, nil, "goal", "show", "g1")
	if r.code != ExitOK {
		t.Fatalf("goal show: %+v", r)
	}
	if strings.Contains(r.stdout, reason) {
		t.Errorf("goal show still prints the old block reason:\n%s", r.stdout)
	}
	if strings.Contains(r.stdout, "blocked") {
		t.Errorf("goal show still prints blocked:\n%s", r.stdout)
	}
}
