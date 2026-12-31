package planner

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
)

// dcrTask returns one task owning its own file f, depending on deps.
func dcrTask(id string, deps ...string) string {
	d := make([]string, len(deps))
	for i, x := range deps {
		d[i] = fmt.Sprintf("%q", x)
	}
	return fmt.Sprintf(`{"id": %q, "title": "T %s", "kind": "implement", "spec": "do %s", "acceptance": ["%s works"],
   "checks": ["go test -run Test%s ./%s/"], "owns": ["%s/%s.go"], "depends_on": [%s], "size": "S", "complexity": "medium", "complexity_reason": "ordinary logic"}`,
		id, id, id, id, strings.ToUpper(id), id, id, id, strings.Join(d, ", "))
}

// dcrPlan returns a plan of the given tasks.
func dcrPlan(tasks ...string) string {
	return `{"goal": "Add greeting", "assumptions": [], "tasks": [` + strings.Join(tasks, ",\n") + `]}`
}

// dcrChain is a chain a->b->c->d of tasks owning unrelated files.
func dcrChain() string {
	return dcrPlan(dcrTask("a"), dcrTask("b", "a"), dcrTask("c", "b"), dcrTask("d", "c"))
}

// dcrWide is the same tasks without dependencies.
func dcrWide() string {
	return dcrPlan(dcrTask("a"), dcrTask("b"), dcrTask("c"), dcrTask("d"))
}

func TestDeepChainPlanIsRevisedOnceAndWidePlanKept(t *testing.T) {
	t.Parallel()
	wide := dcrWide()
	f := runner.NewFake(runner.Script{runner.RolePlanner: {step(dcrChain(), 0.5), step(wide, 0.25), step(dcrChain(), 0)}})
	o, _ := brvOptions(t, f)
	res, err := Generate(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 2 || res.Revision != RevisionKept || string(res.Raw) != wide {
		t.Errorf("calls = %d, revision = %q, raw = %s; want 2 calls and the revised wide plan", res.Calls, res.Revision, res.Raw)
	}
	for _, task := range res.Plan.Tasks {
		if len(task.DependsOn) != 0 {
			t.Errorf("task %q depends on %q, want none", task.ID, task.DependsOn)
		}
	}
	calls := f.Calls()
	if len(calls) != 2 {
		t.Fatalf("%d calls, want 2", len(calls))
	}
	for _, want := range []string{
		"# Warnings about your plan",
		"the longest dependency chain has 4 levels",
		"a -> b -> c -> d",
		"shorten a deep chain: tasks that would own the same files can only run one after another, so merge them into one task",
		"give each task its own files (one file per part, with a small first task that defines the shared types so the rest run in parallel on it)",
		"remove every dependency a task does not need for code",
	} {
		if !strings.Contains(strings.ToLower(calls[1].Prompt), strings.ToLower(want)) {
			t.Errorf("revision prompt missing %q:\n%s", want, calls[1].Prompt)
		}
	}
}

func TestDeepChainStillDeepRevisionIsKeptWithoutSecondCall(t *testing.T) {
	t.Parallel()
	revised := dcrPlan(dcrTask("a"), dcrTask("b", "a"), dcrTask("c", "b"), dcrTask("d", "c"), dcrTask("e"))
	f := runner.NewFake(runner.Script{runner.RolePlanner: {step(dcrChain(), 0.5), step(revised, 0.25), step(dcrWide(), 0)}})
	o, _ := brvOptions(t, f)
	res, err := Generate(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 2 || res.Revision != RevisionKept || string(res.Raw) != revised {
		t.Errorf("calls = %d, revision = %q, raw = %s; want 2 calls and the still-deep revised plan", res.Calls, res.Revision, res.Raw)
	}
	if got := len(f.Calls()); got != 2 {
		t.Errorf("%d runner calls, want 2", got)
	}
}

func TestWidePlanMakesNoDeepChainRevision(t *testing.T) {
	t.Parallel()
	f := runner.NewFake(runner.Script{runner.RolePlanner: {step(dcrWide(), 0.5), step(dcrChain(), 0)}})
	o, _ := brvOptions(t, f)
	res, err := Generate(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 1 || res.Revision != RevisionNone || string(res.Raw) != dcrWide() {
		t.Errorf("calls = %d, revision = %q, raw = %s; want one call and no revision", res.Calls, res.Revision, res.Raw)
	}
	if got := len(f.Calls()); got != 1 {
		t.Errorf("%d runner calls, want 1", got)
	}
}
