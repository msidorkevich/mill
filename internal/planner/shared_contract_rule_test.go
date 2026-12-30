package planner

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
)

func TestSharedContractRuleInPrompt(t *testing.T) {
	t.Parallel()
	p := strings.Join(strings.Fields(Prompt("goal", "survey", nil)), " ")
	for _, want := range []string{
		"Tasks that change a shared contract (how something is opened, published or reported) come before the tasks that rely on that behaviour, and those tasks depend on them.",
		"Tasks that can run in parallel must not own test files of the same Go package or Gradle module",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}

// scrPlan returns a two-task plan with no dependencies; task a owns a test file of internal/foo
// and task b owns one of package pkg.
func scrPlan(pkg string) string {
	return `{"goal": "Add greeting", "assumptions": [], "tasks": [
  {"id": "a", "title": "A", "kind": "implement", "spec": "do a", "acceptance": ["a works"],
   "checks": ["go test -run TestA ./internal/foo/"], "owns": ["internal/foo/a_test.go"], "depends_on": [], "size": "S", "complexity": "medium", "complexity_reason": "ordinary logic"},
  {"id": "b", "title": "B", "kind": "implement", "spec": "do b", "acceptance": ["b works"],
   "checks": ["go test -run TestB ./` + pkg + `/"], "owns": ["` + pkg + `/b_test.go"], "depends_on": [], "size": "S", "complexity": "medium", "complexity_reason": "ordinary logic"}]}`
}

func TestSharedContractParallelTestPackagePlanIsRevisedOnce(t *testing.T) {
	t.Parallel()
	parallel, split := scrPlan("internal/foo"), scrPlan("internal/bar")
	f := runner.NewFake(runner.Script{runner.RolePlanner: {step(parallel, 0.5), step(split, 0.25), step(parallel, 0)}})
	o, _ := brvOptions(t, f)
	res, err := Generate(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 2 || res.Revision != RevisionKept || string(res.Raw) != split {
		t.Errorf("result = %+v; want the revised plan kept after 2 calls", res)
	}
	if deps := res.Plan.Tasks[1].DependsOn; len(deps) != 0 {
		t.Errorf("task b depends_on = %q, want none: the tests moved to another package", deps)
	}
	calls := f.Calls()
	if len(calls) != 2 {
		t.Fatalf("%d calls, want 2", len(calls))
	}
	for _, want := range []string{
		"# Warnings about your plan",
		`tasks "a" and "b" can run in parallel and both own test files of package internal/foo; make one depend on the other`,
		"put the tests of one package or module in one test task, or give them to tasks that own different packages, instead of two parallel tasks sharing a test package (do not use depends_on to chain them)",
		strings.TrimSpace(parallel),
	} {
		flat := strings.Join(strings.Fields(calls[1].Prompt), " ")
		if !strings.Contains(calls[1].Prompt, want) && !strings.Contains(flat, want) {
			t.Errorf("revision prompt missing %q", want)
		}
	}
	if strings.Contains(calls[1].Prompt, "make one of two parallel tasks sharing a test package depend on the other") {
		t.Error("revision prompt still asks to chain parallel tasks that share a test package")
	}
	if strings.Contains(calls[1].Prompt, "broad test run") {
		t.Error("revision prompt names a broad check the plan does not have")
	}
}
