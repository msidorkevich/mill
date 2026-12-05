package cli

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// planTreeDiamond is a diamond: a is the root, b and c depend on a, d depends on b and c.
func planTreeDiamond() string {
	task := func(id string, deps string) string {
		return fmt.Sprintf(`{"id": %q, "title": "T %s", "kind": "implement", "spec": "x", "acceptance": ["x"],
     "checks": ["true"], "owns": ["%s.go"], "depends_on": [%s], "size": "S", "complexity": "low", "model": "haiku"}`, id, id, id, deps)
	}
	return `{"goal": "Diamond", "tasks": [` + strings.Join([]string{
		task("a", ""), task("b", `"a"`), task("c", `"a"`), task("d", `"b", "c"`),
	}, ",\n") + `]}`
}

// planTreeGoal creates a goal g1 with the diamond plan, approved when approve is set.
func planTreeGoal(t *testing.T, approve bool) string {
	t.Helper()
	root := planRepo(t)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, planTreeDiamond())); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if approve {
		if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
			t.Fatalf("approve: %+v", r)
		}
	}
	return root
}

// planTreeBlock returns the lines between "Graph:" and the "Tasks (" heading.
func planTreeBlock(t *testing.T, out string) string {
	t.Helper()
	_, rest, ok := strings.Cut(out, "\nGraph:\n")
	if !ok {
		t.Fatalf("no Graph: section in:\n%s", out)
	}
	block, _, ok := strings.Cut(rest, "\nTasks (")
	if !ok {
		t.Fatalf("no Tasks section after Graph in:\n%s", out)
	}
	return block
}

func TestPlanShowDrawsTaskTree(t *testing.T) {
	t.Parallel()
	root := planTreeGoal(t, false)
	r := run(t, root, nil, "plan", "show", "g1")
	if r.code != ExitOK {
		t.Fatalf("plan show: %+v", r)
	}
	if strings.Contains(r.stdout, "\x1b") {
		t.Errorf("non-terminal output has escape bytes:\n%q", r.stdout)
	}
	want := `  ○ a      pending
  ├─ ○ b   pending
  ├─ ○ c   pending
  └─▶ ○ d  pending  ⇐ joins b, c
`
	got := planTreeBlock(t, r.stdout)
	if got != want {
		t.Errorf("Graph block:\n%s\nwant:\n%s", got, want)
	}
}

func TestPlanShowColorForcedShowsStatusColours(t *testing.T) {
	t.Parallel()
	root := planTreeGoal(t, true)
	setStatus(t, root, "g1/a", "landed")
	setStatus(t, root, "g1/b", "failed")
	r := runEnv(t, root, Env{Getenv: fakeGetenv(nil)}, "plan", "show", "g1", "--color")
	if r.code != ExitOK {
		t.Fatalf("plan show: %+v", r)
	}
	block := planTreeBlock(t, r.stdout)
	for _, want := range []string{"\x1b[32m", "\x1b[31m", "\x1b[90m", "landed", "failed", "pending"} {
		if !strings.Contains(block, want) {
			t.Errorf("Graph block lacks %q:\n%q", want, block)
		}
	}
}

func TestPlanShowNoColorEnvDisablesColour(t *testing.T) {
	t.Parallel()
	root := planTreeGoal(t, true)
	setStatus(t, root, "g1/a", "landed")
	r := runEnv(t, root, Env{Getenv: fakeGetenv(map[string]string{"NO_COLOR": "1"})}, "plan", "show", "g1", "--color")
	if r.code != ExitOK {
		t.Fatalf("plan show: %+v", r)
	}
	if strings.Contains(r.stdout, "\x1b") {
		t.Errorf("NO_COLOR output has escape bytes:\n%q", r.stdout)
	}
	if !strings.Contains(planTreeBlock(t, r.stdout), "landed") {
		t.Errorf("status missing:\n%s", r.stdout)
	}
}

func TestPlanTreeShowsRunningPhase(t *testing.T) {
	t.Parallel()
	root := planTreeGoal(t, true)
	setStatus(t, root, "g1/a", "landed")
	s := openTestStore(t, root)
	ctx := context.Background()
	if err := s.SetTaskStatus(ctx, "g1/b", store.TaskRunning, store.PhaseGate, "test"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, "g1/c", store.TaskRunning, store.PhaseImplement, "test"); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "plan", "show", "g1")
	if r.code != ExitOK {
		t.Fatalf("plan show: %+v", r)
	}
	want := `  ✔ a      landed
  ├─ ◐ b   running (gate)
  ├─ ● c   running (implement)
  └─▶ ○ d  pending  ⇐ joins b, c
`
	if got := planTreeBlock(t, r.stdout); got != want {
		t.Errorf("Graph block:\n%s\nwant:\n%s", got, want)
	}
}
