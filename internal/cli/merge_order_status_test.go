package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/store"
)

// mergeOrderRepo is the approved validPlan goal g1, in which g1/b depends on g1/a, with g1/a
// published as PR #11 onto main and g1/b published as PR #12 onto onto, and a successful CI
// result for g1/b's head, so g1/b is ci-green. Stacked on g1/a (onto review/g1/a), g1/b waits
// for #11 in merge order; onto main it does not.
func mergeOrderRepo(t *testing.T, onto string) string {
	t.Helper()
	root := planRepo(t)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, validPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	wavesTPublish(t, root, "g1/a", "main", "https://github.com/o/r/pull/11")
	wavesTPublish(t, root, "g1/b", onto, "https://github.com/o/r/pull/12")
	s := openTestStore(t, root)
	ctx := context.Background()
	if _, err := s.AppendEvent(ctx, cistatus.Event, "g1", "g1/b", map[string]any{"sha": "abc", "state": "success",
		"draft": false, "mergeable": "mergeable"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetCIStatus(ctx, "g1/b", "abc", "success"); err != nil {
		t.Fatal(err)
	}
	if tk, err := s.GetTask(ctx, "g1/b"); err != nil || tk.Status != store.TaskCIGreen {
		t.Fatalf("g1/b = %+v, %v; want ci-green", tk, err)
	}
	return root
}

func TestTaskListShowsMergeOrderWait(t *testing.T) {
	t.Parallel()
	root := mergeOrderRepo(t, "review/g1/a")
	r := run(t, root, nil, "task", "list")
	if r.code != ExitOK || !strings.Contains(r.stdout, "ci-green, waits for #11 (merge order)") {
		t.Errorf("task list does not show the merge order wait: %+v", r)
	}
	if j := run(t, root, nil, "task", "list", "--json"); j.code != ExitOK || !strings.Contains(j.stdout, `"status": "ci-green"`) ||
		strings.Contains(j.stdout, "merge order") {
		t.Errorf("task list --json changed: %+v", j)
	}
}

func TestTaskListKeepsPlainCIGreenWhenUnstacked(t *testing.T) {
	t.Parallel()
	root := mergeOrderRepo(t, "main")
	r := run(t, root, nil, "task", "list")
	if r.code != ExitOK || !strings.Contains(r.stdout, "ci-green") || strings.Contains(r.stdout, "merge order") {
		t.Errorf("task list of an unstacked ci-green task = %+v, want plain ci-green", r)
	}
}

func TestGoalShowShowsMergeOrderWait(t *testing.T) {
	t.Parallel()
	root := mergeOrderRepo(t, "review/g1/a")
	r := run(t, root, nil, "goal", "show", "g1")
	if r.code != ExitOK || !strings.Contains(r.stdout, "ci-green, waits for #11 (merge order)") {
		t.Errorf("goal show does not show the merge order wait: %+v", r)
	}
	if j := run(t, root, nil, "goal", "show", "g1", "--json"); j.code != ExitOK || !strings.Contains(j.stdout, `"status": "ci-green"`) ||
		strings.Contains(j.stdout, "merge order") {
		t.Errorf("goal show --json changed: %+v", j)
	}
}

func TestGoalShowKeepsPlainCIGreenWhenUnstacked(t *testing.T) {
	t.Parallel()
	root := mergeOrderRepo(t, "main")
	r := run(t, root, nil, "goal", "show", "g1")
	if r.code != ExitOK || !strings.Contains(r.stdout, "ci-green") || strings.Contains(r.stdout, "merge order") {
		t.Errorf("goal show of an unstacked ci-green task = %+v, want plain ci-green", r)
	}
}
